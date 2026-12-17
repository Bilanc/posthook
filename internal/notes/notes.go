// Package notes moves posthook's line-attribution git notes
// (refs/notes/posthook) between a repo and its remote.
//
// Notes are a shared ref, so two machines that both commit will diverge.
// A bare `git push` of a diverged notes ref is rejected as non-fast-forward
// and a plain `git fetch` into the same ref prints a rejection on every
// fetch. Both are avoided here by never fetching straight into the local
// notes ref:
//
//   - remote notes are fetched (forced) into a tracking ref,
//     refs/notes/posthook-remote, which can never conflict with local writes;
//   - the tracking ref is then merged into refs/notes/posthook with
//     `git notes merge`. Notes for different commits merge trivially; on the
//     rare same-commit conflict the local note wins (-s ours) and no merge
//     state is left behind. The one exception is a local note that was
//     derived (`posthook notes carry`): it gives way to a note that was
//     recorded, or to a derived one that credits as much (see reconcile);
//   - only after that merge is the local ref pushed, so the push is always a
//     fast-forward.
//
// Every operation is best-effort and time-boxed: a slow or unreachable
// remote must never stall the user's own git command for long, and a
// failure is only ever reported at debug level.
package notes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/logx"
	"github.com/bilanc/posthook/internal/paths"
)

const (
	// TrackingRef is where remote notes land before being merged locally.
	TrackingRef = paths.NotesRef + "-remote"

	// FetchRefspec is the refspec added to remote.<name>.fetch so a bare
	// `git fetch` / `git pull` carries teammates' notes down at no extra
	// network cost. (Git ignores configured refspecs when the command names
	// its own, e.g. `git pull origin main`; the shadow fetches notes
	// explicitly in that case.) Forced (+) because the tracking ref is only
	// ever written by fetch, so overwriting it is always correct.
	//
	// It is a pattern (trailing *) on purpose. Git aborts a fetch with
	// "fatal: couldn't find remote ref" when a configured *exact* refspec
	// names a ref the remote does not have, which is every repo until the
	// first notes push. A pattern that matches nothing is skipped silently,
	// and the * still matches the empty string, so refs/notes/posthook lands
	// in refs/notes/posthook-remote exactly as before.
	FetchRefspec = "+" + paths.NotesRef + "*:" + TrackingRef + "*"

	// exactRefspec is the non-pattern form earlier releases wrote. It broke
	// bare `git fetch` / `git pull` in every repo whose remote had no notes
	// ref yet, so it is replaced by FetchRefspec wherever it is found.
	exactRefspec = "+" + paths.NotesRef + ":" + TrackingRef

	// legacyRefspec is what posthook <= 0.2.x added to both fetch and push.
	// It made bare `git push` fail and `git fetch` warn once notes diverged,
	// so it is removed wherever it is found.
	legacyRefspec = paths.NotesRef + ":" + paths.NotesRef

	networkTimeout = 20 * time.Second

	// commitsTimeout bounds one fetch of commits by name (FetchCommits). It
	// downloads objects, which the notes ref alone never takes long to do.
	commitsTimeout = 2 * time.Minute

	// maxSingleFetches bounds the one-at-a-time fetches FetchCommits falls
	// back to when the remote refuses one of the commits it was asked for.
	maxSingleFetches = 40
)

// Enabled reports whether notes transport is on. POSTHOOK_NOTES_SYNC=0 turns
// it off for people who want attribution to stay on their own machine.
func Enabled() bool {
	return os.Getenv("POSTHOOK_NOTES_SYNC") != "0"
}

// EnsureRefspec makes sure remote.<remote>.fetch carries FetchRefspec and
// that the exact and legacy refspecs are gone (the legacy one from push
// too). Returns true iff git config was modified. Purely local; never
// touches the network.
func EnsureRefspec(repoRoot, remote string) bool {
	if remote == "" {
		remote = "origin"
	}
	if gitx.Run(repoRoot, "config", "--get", "remote."+remote+".url") == "" {
		return false
	}
	changed := RepairRefspec(repoRoot, remote)
	fetchKey := "remote." + remote + ".fetch"
	if !hasConfigValue(repoRoot, fetchKey, FetchRefspec) {
		gitx.Run(repoRoot, "config", "--add", fetchKey, FetchRefspec)
		changed = true
	}
	return changed
}

// RepairRefspec removes the refspecs earlier releases wrote that break the
// user's own git commands: the exact and legacy fetch refspecs make a bare
// `git fetch` / `git pull` abort with "couldn't find remote ref" while the
// remote has no notes ref yet, and the legacy push refspec makes a bare
// `git push` fail while the local notes ref does not exist. A remote whose
// fetch refspec was broken gets FetchRefspec in its place, so transport
// stays configured; a remote that never had one is left alone.
//
// remote == "" repairs every remote. Only the repository's local config is
// read and written: that is the only scope posthook ever wrote to, and
// reading the effective (system + global + local) config would report a
// repair for a refspec inherited from a scope this never edits. Cheap — a
// single `git config` read when there is nothing to fix — which is why the
// git shadow can afford to run it before every push, fetch and pull.
// Returns true iff git config was modified.
func RepairRefspec(repoRoot, remote string) bool {
	keyPattern := `^remote\..*\.(fetch|push)$`
	if remote != "" {
		keyPattern = "^" + regexpQuote("remote."+remote) + `\.(fetch|push)$`
	}
	type remoteConfig struct {
		brokenFetch, brokenPush []string
		hasCurrent              bool
	}
	byRemote := map[string]*remoteConfig{}
	var order []string
	for _, line := range strings.Split(gitx.Run(repoRoot, "config", "--local", "--get-regexp", keyPattern), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name, kind := splitRemoteKey(key)
		if name == "" {
			continue
		}
		rc := byRemote[name]
		if rc == nil {
			rc = &remoteConfig{}
			byRemote[name] = rc
			order = append(order, name)
		}
		switch {
		case kind == "fetch" && (value == exactRefspec || value == legacyRefspec):
			rc.brokenFetch = appendUnique(rc.brokenFetch, value)
		case kind == "fetch" && value == FetchRefspec:
			rc.hasCurrent = true
		case kind == "push" && value == legacyRefspec:
			rc.brokenPush = appendUnique(rc.brokenPush, value)
		}
	}
	changed := false
	for _, name := range order {
		rc := byRemote[name]
		fetchKey := "remote." + name + ".fetch"
		for _, v := range rc.brokenFetch {
			gitx.Run(repoRoot, "config", "--local", "--unset-all", fetchKey, "^"+regexpQuote(v)+"$")
			changed = true
		}
		if len(rc.brokenFetch) > 0 && !rc.hasCurrent {
			gitx.Run(repoRoot, "config", "--local", "--add", fetchKey, FetchRefspec)
		}
		for _, v := range rc.brokenPush {
			gitx.Run(repoRoot, "config", "--local", "--unset-all", "remote."+name+".push", "^"+regexpQuote(v)+"$")
			changed = true
		}
	}
	return changed
}

// RemoveTransport strips every refspec posthook has ever written — the
// current pattern fetch refspec, the exact and legacy fetch forms, and the
// legacy push form — from every remote in the repo's local config. The
// inverse of EnsureRefspec, for uninstall. Returns true iff config was
// modified. Purely local; never touches the network.
func RemoveTransport(repoRoot string) bool {
	changed := false
	for _, line := range strings.Split(gitx.Run(repoRoot, "config", "--local", "--get-regexp", `^remote\..*\.(fetch|push)$`), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name, kind := splitRemoteKey(key)
		if name == "" {
			continue
		}
		ours := false
		switch kind {
		case "fetch":
			ours = value == FetchRefspec || value == exactRefspec || value == legacyRefspec
		case "push":
			ours = value == legacyRefspec
		}
		if !ours {
			continue
		}
		if err := gitx.Exec(repoRoot, "config", "--local", "--unset-all", key, "^"+regexpQuote(value)+"$"); err == nil {
			changed = true
		}
	}
	return changed
}

// DeleteLocalRefs removes the two local refs posthook creates — the notes
// ref (refs/notes/posthook) and the fetch tracking ref
// (refs/notes/posthook-remote) — and nothing else: other notes refs
// (refs/notes/commits, refs/notes/ai, even refs/notes/posthook-custom) are
// someone else's. The remote is never contacted; notes already pushed stay
// there and a reinstall fetches them straight back. Returns how many refs
// were deleted.
func DeleteLocalRefs(repoRoot string) int {
	n := 0
	for _, ref := range []string{paths.NotesRef, TrackingRef} {
		if !RefExists(repoRoot, ref) {
			continue
		}
		if err := gitx.Exec(repoRoot, "update-ref", "-d", ref); err != nil {
			logx.Debugf("notes: delete %s: %v", ref, err)
			continue
		}
		n++
	}
	return n
}

// splitRemoteKey turns "remote.<name>.fetch" into ("<name>", "fetch").
func splitRemoteKey(key string) (name, kind string) {
	rest, ok := strings.CutPrefix(key, "remote.")
	if !ok {
		return "", ""
	}
	i := strings.LastIndex(rest, ".")
	if i <= 0 {
		return "", ""
	}
	return rest[:i], rest[i+1:]
}

func appendUnique(list []string, v string) []string {
	for _, have := range list {
		if have == v {
			return list
		}
	}
	return append(list, v)
}

// Fetch pulls the remote's notes into the tracking ref and merges them into
// the local notes ref. A remote with no notes ref yet is not an error: the
// pattern refspec simply matches nothing and no refs are created (check
// RefExists(TrackingRef) to tell the two apart). An error means the fetch
// itself failed, e.g. the remote was unreachable.
func Fetch(repoRoot, remote string) error {
	if remote == "" {
		remote = "origin"
	}
	if _, err := runTimed(repoRoot, "fetch", "--quiet", "--no-tags", remote, FetchRefspec); err != nil {
		logx.Debugf("notes: fetch from %s: %v", remote, err)
		return err
	}
	return MergeTracking(repoRoot)
}

// MergeTracking folds refs/notes/posthook-remote into refs/notes/posthook.
// It is a local operation, so it is also run after an ordinary fetch/pull
// that carried the tracking ref down via FetchRefspec. A no-op when the
// tracking ref is absent.
func MergeTracking(repoRoot string) error {
	if !RefExists(repoRoot, TrackingRef) {
		return nil
	}
	if !RefExists(repoRoot, paths.NotesRef) {
		_, err := runLocal(repoRoot, "update-ref", paths.NotesRef, TrackingRef)
		return err
	}
	local := gitx.Run(repoRoot, "rev-parse", "--verify", "--quiet", paths.NotesRef)
	tracking := gitx.Run(repoRoot, "rev-parse", "--verify", "--quiet", TrackingRef)
	if local == tracking {
		return nil
	}
	switch gitx.Run(repoRoot, "merge-base", local, tracking) {
	case tracking:
		// The remote has nothing that is not here already.
		return nil
	case local:
		// Nothing here that the remote does not have: the merge below only
		// moves the ref forward, and whatever the remote says stands.
	default:
		// Both sides wrote notes the other has not seen.
		reconcile(repoRoot)
	}
	if _, err := runCommitting(repoRoot, nil, "notes", "--ref="+paths.NotesRef, "merge", "--quiet", "-s", "ours", TrackingRef); err != nil {
		// Leave no half-merge behind.
		_, _ = runLocal(repoRoot, "notes", "--ref="+paths.NotesRef, "merge", "--abort")
		return err
	}
	return nil
}

// Preview makes a throwaway repository that holds the notes as a Fetch from
// remote would leave them in repoRoot: the local notes ref with the remote's
// notes merged into it, and the tracking ref. It is what a dry run reads, so
// that it says what a real run would do without doing any of it: no ref of
// repoRoot is created, moved or deleted, the notes refs least of all.
//
// published is what remote's notes ref holds (see Published).
//
// The remote's notes are downloaded into repoRoot's object store, where
// nothing points at them (as `git fetch --dry-run` downloads what it would
// fetch). The throwaway repository borrows repoRoot's objects and has refs
// of its own, and the merge is made there. It is marked as this process's
// own (gitx.OwnRepository): a variable in the environment that points git
// at a repository (GIT_DIR, GIT_COMMON_DIR) points it at repoRoot, and must
// not reach the commands meant for the throwaway one. Call discard when
// done with it.
func Preview(repoRoot, remote string) (scratch, published string, discard func(), err error) {
	if published, err = Published(repoRoot, remote); err != nil {
		return "", "", nil, err
	}
	// A fetch from a remote without notes leaves the tracking ref as it is,
	// and that is what gets merged then.
	tracking := published
	if tracking == "" {
		tracking = gitx.Run(repoRoot, "rev-parse", "--verify", "--quiet", TrackingRef)
	}

	if scratch, err = os.MkdirTemp("", "posthook-notes-preview-"); err != nil {
		return "", "", nil, err
	}
	forget := gitx.OwnRepository(scratch)
	discard = func() {
		forget()
		_ = os.RemoveAll(scratch)
	}
	if err = borrowObjects(scratch, repoRoot); err == nil {
		if local := gitx.Run(repoRoot, "rev-parse", "--verify", "--quiet", paths.NotesRef); local != "" {
			_, err = runLocal(scratch, "update-ref", paths.NotesRef, local)
		}
	}
	if err == nil && tracking != "" {
		_, err = runLocal(scratch, "update-ref", TrackingRef, tracking)
	}
	if err == nil {
		err = MergeTracking(scratch)
	}
	if err != nil {
		discard()
		return "", "", nil, err
	}
	return scratch, published, discard, nil
}

// Published asks remote what its notes ref holds right now and returns the
// commit it is at, with that commit in repoRoot's object store. Empty when
// the remote has no notes ref.
//
// The tracking ref cannot answer this. There is one for all remotes, and a
// fetch from a remote without notes leaves it where the last fetch from
// another remote put it. No ref of repoRoot is moved.
func Published(repoRoot, remote string) (string, error) {
	if remote == "" {
		remote = "origin"
	}
	out, err := runTimed(repoRoot, "ls-remote", remote, paths.NotesRef)
	if err != nil {
		logx.Debugf("notes: ls-remote %s: %v", remote, err)
		return "", err
	}
	tip := ""
	for _, line := range strings.Split(out, "\n") {
		// The pattern also matches a ref that only ends in the name.
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && ref == paths.NotesRef && objectNameRE.MatchString(sha) {
			tip = sha
		}
	}
	if tip == "" {
		return "", nil
	}
	if have, _ := gitx.HasObject(repoRoot, tip); have {
		return tip, nil
	}
	// --refmap= is what keeps this fetch from moving the tracking ref that a
	// configured refspec (EnsureRefspec) maps the notes to.
	if _, err := runTimed(repoRoot, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--refmap=", remote, paths.NotesRef); err != nil {
		logx.Debugf("notes: fetch from %s: %v", remote, err)
		return "", err
	}
	if have, _ := gitx.HasObject(repoRoot, tip); !have {
		return "", fmt.Errorf("the notes on %s changed while they were read; run it again", remote)
	}
	return tip, nil
}

// borrowObjects makes dir an empty repository that reads the objects of the
// repository at repoRoot as well as its own (an alternate), and writes only
// to its own.
func borrowObjects(dir, repoRoot string) error {
	objects := gitx.Run(repoRoot, "rev-parse", "--git-path", "objects")
	if objects == "" {
		return errors.New("not a git repository: " + repoRoot)
	}
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(repoRoot, objects)
	}
	objects, _ = filepath.Abs(objects)
	// Where repoRoot reads objects from is where dir has to: its object
	// store, and the stores the environment adds to it for repoRoot. dir's
	// own commands run without that part of the environment.
	borrowed := append([]string{objects}, filepath.SplitList(os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"))...)
	var alternates strings.Builder
	for _, store := range borrowed {
		// One store per line. A path the file cannot hold as it is (a line
		// break in it, or a quote in front) is left out.
		if store == "" || !filepath.IsAbs(store) || strings.ContainsAny(store, "\n") || strings.HasPrefix(store, `"`) {
			continue
		}
		alternates.WriteString(filepath.ToSlash(store) + "\n")
	}
	if !strings.HasPrefix(alternates.String(), filepath.ToSlash(objects)+"\n") {
		return errors.New("cannot borrow the objects of the repository at " + repoRoot)
	}
	// No template: nobody's hooks belong in it. The same object names as the
	// repository it borrows from, whatever new repositories get by default;
	// a git too old to be told makes the only kind it knows.
	format := gitx.Run(repoRoot, "rev-parse", "--show-object-format")
	named := format == "sha1" || format == "sha256"
	var err error
	if named {
		_, err = runLocal(dir, "init", "--quiet", "--template=", "--object-format="+format, ".")
	}
	if !named || err != nil {
		_, err = runLocal(dir, "init", "--quiet", "--template=", ".")
	}
	if err != nil {
		return err
	}
	info := filepath.Join(dir, ".git", "objects", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "alternates"), []byte(alternates.String()), 0o644)
}

// Unpublished returns those of commits whose note in the local notes ref is
// not the note published has for them: it has none, or another one. These
// are the notes a push would bring the remote. published is the commit the
// remote's notes ref is at (Published), empty for a remote without notes,
// which lacks every note there is.
func Unpublished(repoRoot string, commits []string, published string) []string {
	local := notesAt(repoRoot, paths.NotesRef)
	if len(local) == 0 {
		return nil
	}
	there := map[string]string{}
	if published != "" {
		there = notesAt(repoRoot, published)
	}
	var out []string
	for _, sha := range commits {
		if blob, ok := local[sha]; ok && there[sha] != blob {
			out = append(out, sha)
		}
	}
	return out
}

// notesAt returns the note of every commit that has one in the notes tree
// of rev (a notes ref, or a commit of one), by commit. Empty when there is
// no such revision.
func notesAt(repoRoot, rev string) map[string]string {
	listed := map[string]string{}
	out, err := gitx.Output(repoRoot, "ls-tree", "-r", rev)
	if err != nil {
		return listed
	}
	for _, line := range strings.Split(string(out), "\n") {
		// "<mode> blob <note>\t<the commit's name, cut by slashes as the
		// notes tree fans out>"
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		if commit := strings.ReplaceAll(path, "/", ""); objectNameRE.MatchString(commit) {
			listed[commit] = fields[2]
		}
	}
	return listed
}

// reconcile settles, before a merge of two notes refs that have each moved,
// the commits that have one note here and a different one on the remote,
// where the local one is not the one to keep.
//
// A note recorded for a commit has one writer, the machine that made the
// commit, so "the local note wins" never loses anything. A derived note
// (`posthook notes carry`, marked by its "carried" list) can be written by
// any machine, from whichever of the original commits it had, and two of
// them can differ. If each machine kept its own, a machine that never pushes
// would never read what everyone else reads, and whoever pushed last would
// decide what that is. So a local derived note gives way to the remote's:
// always when that one was recorded, and when it was derived too unless the
// local one credits more lines. The remote's note is copied over the local
// one, and the merge that follows finds nothing to resolve.
//
// A local note that was recorded is never replaced. Best-effort: a note this
// cannot read is left to the merge, which keeps the local one.
func reconcile(repoRoot string) {
	out := gitx.Run(repoRoot, "diff-tree", "-r", "--no-renames", TrackingRef, paths.NotesRef)
	if out == "" {
		return
	}
	// The same commit can sit at different paths in the two trees (a notes
	// tree fans out into directories as it grows), so each side is collected
	// by commit, not by path.
	type sides struct{ remote, local string }
	byCommit := map[string]*sides{}
	var order []string
	for _, line := range strings.Split(out, "\n") {
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) < 5 {
			continue
		}
		commit := strings.ReplaceAll(path, "/", "")
		if !objectNameRE.MatchString(commit) {
			continue
		}
		s := byCommit[commit]
		if s == nil {
			s = &sides{}
			byCommit[commit] = s
			order = append(order, commit)
		}
		if blob := fields[2]; strings.Trim(blob, "0") != "" {
			s.remote = blob
		}
		if blob := fields[3]; strings.Trim(blob, "0") != "" {
			s.local = blob
		}
	}
	for _, commit := range order {
		s := byCommit[commit]
		if s.remote == "" || s.local == "" || s.remote == s.local {
			continue
		}
		local, lerr := gitx.Output(repoRoot, "cat-file", "blob", s.local)
		remote, rerr := gitx.Output(repoRoot, "cat-file", "blob", s.remote)
		if lerr != nil || rerr != nil || !remoteNoteWins(local, remote) {
			continue
		}
		if _, err := runCommitting(repoRoot, nil, "notes", "--ref="+paths.NotesRef, "add", "-f", "-C", s.remote, commit); err != nil {
			logx.Debugf("notes: take the remote's note for %s: %v", commit, err)
		}
	}
}

var objectNameRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// remoteNoteWins is the rule reconcile applies to one commit's two notes.
func remoteNoteWins(local, remote []byte) bool {
	type shape struct {
		Files map[string][]struct {
			Lines string `json:"lines"`
		} `json:"files"`
		Carried []string `json:"carried"`
	}
	credited := func(n shape) int {
		total := 0
		for _, entries := range n.Files {
			for _, e := range entries {
				first, last, _ := strings.Cut(e.Lines, "-")
				a, err := strconv.Atoi(first)
				if err != nil {
					continue
				}
				b := a
				if last != "" {
					if b, err = strconv.Atoi(last); err != nil {
						continue
					}
				}
				if b >= a {
					total += b - a + 1
				}
			}
		}
		return total
	}
	var l, r shape
	if json.Unmarshal(local, &l) != nil || l.Files == nil || len(l.Carried) == 0 {
		return false // not derived: the local note stays, as it always has
	}
	if json.Unmarshal(remote, &r) != nil || r.Files == nil {
		return false
	}
	if len(r.Carried) == 0 {
		return true
	}
	// The one that is already published stays unless this one says more.
	return credited(l) <= credited(r)
}

// Add writes body as the note of commit in the local notes ref. A note that
// is already there is left alone and reported as an error.
func Add(repoRoot, commit string, body []byte) error {
	_, err := runCommitting(repoRoot, body, "notes", "--ref="+paths.NotesRef, "add", "-F", "-", commit)
	return err
}

// FetchCommits asks the remote for commits by name: the commits of a branch
// that was merged and deleted are on no branch any more, but the host still
// has them (GitLab under refs/merge-requests, GitHub under refs/pull) and
// hands them out when asked for by name. Returns how many of shas the
// repository has afterwards. Best-effort: a commit the remote no longer has
// is skipped.
func FetchCommits(repoRoot, remote string, shas []string) int {
	if remote == "" {
		remote = "origin"
	}
	var want []string
	for _, sha := range shas {
		if objectNameRE.MatchString(sha) {
			want = append(want, sha)
		}
	}
	if len(want) == 0 {
		return 0
	}
	fetch := func(timeout time.Duration, shas ...string) error {
		args := append([]string{"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", remote}, shas...)
		_, err := runWithin(timeout, repoRoot, args...)
		return err
	}
	// All at once; a remote that refuses one of them refuses the request, so
	// then one at a time, the first ones first.
	if err := fetch(commitsTimeout, want...); err != nil && len(want) > 1 {
		logx.Debugf("notes: fetch %d commit(s) from %s: %v", len(want), remote, err)
		for i, sha := range want {
			if i == maxSingleFetches {
				break
			}
			_ = fetch(networkTimeout, sha)
		}
	}
	have := 0
	for _, sha := range want {
		if ok, err := gitx.HasObject(repoRoot, sha); err == nil && ok {
			have++
		}
	}
	return have
}

// Push merges the remote's current notes into the local ref and then pushes
// the local ref. A no-op when there are no local notes.
func Push(repoRoot, remote string) error {
	if remote == "" {
		remote = "origin"
	}
	if !RefExists(repoRoot, paths.NotesRef) {
		return nil
	}
	// Best-effort: an unreachable remote will fail the push below anyway.
	_ = Fetch(repoRoot, remote)
	if _, err := runTimed(repoRoot, "push", "--quiet", remote, paths.NotesRef+":"+paths.NotesRef); err != nil {
		logx.Debugf("notes: push to %s: %v", remote, err)
		return err
	}
	return nil
}

// RefExists reports whether ref resolves in repoRoot.
func RefExists(repoRoot, ref string) bool {
	return gitx.Run(repoRoot, "rev-parse", "--verify", "--quiet", ref) != ""
}

func hasConfigValue(repoRoot, key, value string) bool {
	for _, l := range strings.Split(gitx.Run(repoRoot, "config", "--get-all", key), "\n") {
		if l == value {
			return true
		}
	}
	return false
}

// regexpQuote escapes value for use as a git-config value regex.
func regexpQuote(value string) string {
	var b strings.Builder
	for _, r := range value {
		if strings.ContainsRune(`.+*?()[]{}|^$\`, r) {
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func runLocal(repoRoot string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repoRoot
	cmd.Env = gitx.Env(repoRoot)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", wrap(args, out, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// fallbackIdentity names the committer of a notes commit made where git has
// none to give: a CI runner with no user.name and user.email.
var fallbackIdentity = []string{
	"GIT_AUTHOR_NAME=posthook", "GIT_AUTHOR_EMAIL=posthook@localhost",
	"GIT_COMMITTER_NAME=posthook", "GIT_COMMITTER_EMAIL=posthook@localhost",
}

// runCommitting is runLocal for a command that commits to the notes ref,
// with stdin fed to it when given. The commit is made as whoever git is
// configured for. Only when it fails and git has no identity to commit with
// is it made again as fallbackIdentity, so the usual case costs no extra git
// call.
func runCommitting(repoRoot string, stdin []byte, args ...string) (string, error) {
	run := func(extra []string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		cmd.Env = append(gitx.Env(repoRoot), extra...)
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		return cmd.CombinedOutput()
	}
	out, err := run(nil)
	if err != nil && !hasIdentity(repoRoot) {
		out, err = run(fallbackIdentity)
	}
	if err != nil {
		return "", wrap(args, out, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// hasIdentity reports whether git can name an author and a committer here.
// `git var` fails exactly when a commit would, whatever language git speaks.
func hasIdentity(repoRoot string) bool {
	return gitx.Exec(repoRoot, "var", "GIT_AUTHOR_IDENT") == nil &&
		gitx.Exec(repoRoot, "var", "GIT_COMMITTER_IDENT") == nil
}

func runTimed(repoRoot string, args ...string) (string, error) {
	return runWithin(networkTimeout, repoRoot, args...)
}

func runWithin(timeout time.Duration, repoRoot string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoRoot
	cmd.Env = append(gitx.Env(repoRoot), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", wrap(args, out, err)
	}
	return strings.TrimSpace(string(out)), nil
}

type gitError struct {
	args []string
	out  string
	err  error
}

func (e *gitError) Error() string {
	msg := "git " + strings.Join(e.args, " ") + ": " + e.err.Error()
	if e.out != "" {
		msg += ": " + e.out
	}
	return msg
}

func (e *gitError) Unwrap() error { return e.err }

func wrap(args []string, out []byte, err error) error {
	return &gitError{args: args, out: strings.TrimSpace(string(out)), err: err}
}

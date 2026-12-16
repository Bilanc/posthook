package commands

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bilanc/posthook/internal/carry"
	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/logx"
	"github.com/bilanc/posthook/internal/notes"

	"github.com/spf13/cobra"
)

const (
	// carryDefaultLimit is how many of the newest commits `notes carry` looks
	// at when it is not told which.
	carryDefaultLimit = 50

	// carryMaxFetched bounds the original commits asked of the remote in one
	// run: the ones whose notes were written last.
	carryMaxFetched = 200

	// carryPushAttempts is how often the push is tried. Each attempt merges
	// the remote's notes first, so a second one only happens when somebody
	// else pushed notes in between.
	carryPushAttempts = 3
)

type carryOptions struct {
	remote  string
	commits string
	limit   int
	noFetch bool
	noPush  bool
	dryRun  bool
}

// carriedCommit is one commit `notes carry` derived a note for.
type carriedCommit struct {
	sha   string
	lines int
	from  int
}

func newNotesCarryCmd(remote *string) *cobra.Command {
	opts := carryOptions{}
	cmd := &cobra.Command{
		Use:   "carry [repo]",
		Short: "Write notes for commits made on the git host (squash, rebase, cherry-pick) and push them",
		Long: `A commit made on the git host has no attribution note: the squash commit of a
merge request, the commits of a "rebase and merge", a cherry-pick made in the
web interface. Nobody's machine recorded it. Its lines are the lines of the
branch commits that do have notes.

carry works the note of such a commit out from the notes of the commits whose
work it holds, writes it to refs/notes/posthook and pushes the ref, so the
attribution is in git for everyone and for good. It is meant to run in CI
after a merge to the main branch:

  posthook notes carry --commits "$CI_COMMIT_BEFORE_SHA..$CI_COMMIT_SHA"    # GitLab CI
  posthook notes carry --commits "${{ github.event.before }}..${{ github.sha }}"  # GitHub Actions

Without --commits it looks at the newest commits of HEAD that have no note.
A commit that has a note is never touched, so running it again changes
nothing. The one thing a later run does for a commit that has a note: when an
earlier run wrote the note here and did not get it to the remote (--no-push,
or a push that failed), the note is pushed.

--dry-run shows what would be written and pushed, and changes no ref, here or
on the remote: what it needs from the remote is downloaded with no ref
pointing at it, and the notes are merged in a temporary repository.
--no-fetch does not contact the remote at all: it works from the notes and
commits already here, and pushes nothing.

It needs no posthook install and no database, only git: a full clone (not a
shallow one), and credentials that may push refs/notes/posthook. The original
commits of a branch that was deleted are fetched from the remote by name.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			root, err := notesRepoRoot(args)
			if err != nil {
				return err
			}
			opts.remote = *remote
			_, err = runNotesCarry(root, opts)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.commits, "commits", "", "Commits to look at: a range (A..B) or a revision (default: the newest commits of HEAD)")
	cmd.Flags().IntVar(&opts.limit, "limit", carryDefaultLimit, "Look at no more than this many commits")
	cmd.Flags().BoolVar(&opts.noFetch, "no-fetch", false, "Do not contact the remote: use the notes and commits already here, and push nothing")
	cmd.Flags().BoolVar(&opts.noPush, "no-push", false, "Write the notes locally and do not push them (a later run without it does)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be written and pushed; change no ref, here or on the remote")
	return cmd
}

// zeroLeftRE matches a range whose left side is the all-zero name a CI system
// gives for "there was no commit before" (the first push of a branch).
var zeroLeftRE = regexp.MustCompile(`^0{7,}\.\.\.?`)

// runNotesCarry is `posthook notes carry` for the repository at root. It
// returns the commits it derived a note for, oldest first.
func runNotesCarry(root string, opts carryOptions) ([]carriedCommit, error) {
	remote := opts.remote
	if remote == "" {
		remote = "origin"
	}
	// notesRoot is the repository the notes are read from. That is root,
	// except in a dry run: there it is a throwaway repository that holds the
	// notes as a fetch would leave them, so the preview says what a real run
	// would do and no ref of root moves.
	notesRoot := root
	// published is the commit the remote's notes ref is at, empty when the
	// remote has no notes. A dry run knows it from the start; a real run
	// asks only when it has a note that may need pushing.
	published, asked := "", false
	switch {
	case opts.noFetch:
	case opts.dryRun:
		scratch, tip, discard, err := notes.Preview(root, remote)
		if err != nil {
			return nil, fmt.Errorf("read attribution notes from %s: %w", remote, err)
		}
		defer discard()
		notesRoot, published, asked = scratch, tip, true
	default:
		// The remote's notes are what there is to derive from, and they say
		// which commits somebody has already written a note for.
		if err := notes.Fetch(root, remote); err != nil {
			return nil, fmt.Errorf("fetch attribution notes from %s: %w", remote, err)
		}
	}

	limit := opts.limit
	if limit <= 0 {
		limit = carryDefaultLimit
	}
	revision := "HEAD"
	if strings.TrimSpace(opts.commits) != "" {
		revision = zeroLeftRE.ReplaceAllString(strings.TrimSpace(opts.commits), "")
	}
	if strings.HasPrefix(revision, "-") {
		return nil, fmt.Errorf("--commits takes a range or a revision, not %q", opts.commits)
	}
	listed, err := gitx.Output(root, "rev-list", "--reverse", "--no-merges", fmt.Sprintf("--max-count=%d", limit), revision, "--")
	if err != nil {
		return nil, fmt.Errorf("list the commits of %q: not a range or revision this clone has", revision)
	}
	commits := strings.Fields(string(listed)) // oldest first

	index := carry.LoadIndex(notesRoot)
	if index.Len() == 0 {
		logx.Info("no attribution notes here or on the remote yet: nothing to carry")
		return nil, nil
	}
	boundary := carry.ShallowBoundary(root)
	var targets []string
	skipped := 0
	for _, sha := range commits {
		switch {
		case index.Has(sha):
		case boundary[sha]:
			skipped++
		default:
			targets = append(targets, sha)
		}
	}
	if skipped > 0 {
		logx.Warnf("this is a shallow clone: %d commit(s) where it was cut are skipped, and nothing can be followed past them. "+
			"Run in a full clone (GIT_DEPTH: 0 on GitLab CI, fetch-depth: 0 on GitHub Actions).", skipped)
	}
	// A commit with a note is not derived for again, but a note that an
	// earlier run derived here may not have reached the remote: that run was
	// told not to push, or its push failed. Whether a note was written and
	// whether it was published are two questions, and this is the second. It
	// is put to the remote itself. The tracking ref is one for all remotes,
	// and after a fetch from a remote without notes it still holds what
	// another remote has.
	var waiting []string
	if !opts.noFetch && !opts.noPush {
		var carriedHere []string
		for _, sha := range commits {
			if index.Note(sha).Derived() {
				carriedHere = append(carriedHere, sha)
			}
		}
		if len(carriedHere) > 0 && !asked {
			if published, err = notes.Published(root, remote); err != nil {
				return nil, fmt.Errorf("read the attribution notes on %s: %w", remote, err)
			}
		}
		if len(carriedHere) > 0 {
			waiting = notes.Unpublished(notesRoot, carriedHere, published)
		}
	}

	var done []carriedCommit
	if len(targets) > 0 {
		if !opts.noFetch {
			if wanted := carry.Wanted(root, index, targets); len(wanted) > 0 {
				if len(wanted) > carryMaxFetched {
					wanted = wanted[:carryMaxFetched]
				}
				got := notes.FetchCommits(root, remote, wanted)
				logx.Debugf("notes carry: fetched %d of %d original commit(s) from %s", got, len(wanted), remote)
			}
		}
		derived := carry.Derive(root, index, targets)
		for _, sha := range targets {
			note := derived[sha]
			if note == nil {
				continue
			}
			body, err := note.Encode()
			if err != nil {
				return done, err
			}
			if !opts.dryRun {
				if err := notes.Add(root, sha, body); err != nil {
					return done, fmt.Errorf("write the note of %s: %w", shortSha(sha), err)
				}
			}
			done = append(done, carriedCommit{sha: sha, lines: note.Lines(), from: len(note.Carried)})
		}
	}

	if len(done) == 0 && len(waiting) == 0 {
		if len(targets) == 0 {
			logx.Infof("nothing to carry: none of the %d commit(s) looked at is without a note", len(commits))
		} else {
			logx.Infof("nothing to carry: none of the %d commit(s) without a note holds lines that a note credits", len(targets))
		}
		return nil, nil
	}
	subject := func(sha string) string { return gitx.Run(root, "show", "-s", "--format=%s", sha) }
	carried, publishing := "carried", "publishing"
	if opts.dryRun {
		carried, publishing = "would carry", "would publish"
	}
	for _, c := range done {
		fmt.Printf("%s %s  %d AI line(s) from %d commit(s)  %s\n", carried, shortSha(c.sha), c.lines, c.from, subject(c.sha))
	}
	for _, sha := range waiting {
		fmt.Printf("%s %s  carried by an earlier run, not on %s yet  %s\n", publishing, shortSha(sha), remote, subject(sha))
	}
	switch {
	case opts.dryRun, opts.noPush:
		return done, nil
	case opts.noFetch:
		// A push starts by fetching the remote's notes, to merge them, and
		// this run was told to stay off the remote.
		logx.Infof("--no-fetch: the notes are written here and not pushed. Run it again without --no-fetch to push them to %s.", remote)
		return done, nil
	}

	var pushErr error
	for attempt := 0; attempt < carryPushAttempts; attempt++ {
		if pushErr = notes.Push(root, remote); pushErr == nil {
			break
		}
	}
	if pushErr != nil {
		return done, fmt.Errorf("the notes are written here but could not be pushed to %s "+
			"(the job's credentials must be allowed to push refs/notes/posthook); run it again to push them: %w", remote, pushErr)
	}
	logx.Infof("pushed refs/notes/posthook to %s", remote)
	return done, nil
}

func shortSha(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

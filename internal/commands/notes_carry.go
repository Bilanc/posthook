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
nothing.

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
	cmd.Flags().BoolVar(&opts.noFetch, "no-fetch", false, "Do not contact the remote for its notes or for missing commits")
	cmd.Flags().BoolVar(&opts.noPush, "no-push", false, "Write the notes locally and do not push them")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be written; write and push nothing")
	return cmd
}

// zeroLeftRE matches a range whose left side is the all-zero name a CI system
// gives for "there was no commit before" (the first push of a branch).
var zeroLeftRE = regexp.MustCompile(`^0{7,}\.\.\.?`)

// runNotesCarry is `posthook notes carry` for the repository at root. It
// returns the commits it derived a note for, oldest first.
func runNotesCarry(root string, opts carryOptions) ([]carriedCommit, error) {
	if !opts.noFetch {
		// The remote's notes are what there is to derive from, and they say
		// which commits somebody has already written a note for.
		if err := notes.Fetch(root, opts.remote); err != nil {
			return nil, fmt.Errorf("fetch attribution notes from %s: %w", opts.remote, err)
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
	listed, err := gitx.Output(root, "rev-list", "--no-merges", fmt.Sprintf("--max-count=%d", limit), revision, "--")
	if err != nil {
		return nil, fmt.Errorf("list the commits of %q: not a range or revision this clone has", revision)
	}
	commits := strings.Fields(string(listed))

	index := carry.LoadIndex(root)
	if index.Len() == 0 {
		logx.Info("no attribution notes here or on the remote yet: nothing to carry")
		return nil, nil
	}
	boundary := carry.ShallowBoundary(root)
	var targets []string
	skipped := 0
	for i := len(commits) - 1; i >= 0; i-- { // oldest first
		switch sha := commits[i]; {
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
	if len(targets) == 0 {
		logx.Infof("nothing to carry: none of the %d commit(s) looked at is without a note", len(commits))
		return nil, nil
	}

	if !opts.noFetch {
		if wanted := carry.Wanted(root, index, targets); len(wanted) > 0 {
			if len(wanted) > carryMaxFetched {
				wanted = wanted[:carryMaxFetched]
			}
			got := notes.FetchCommits(root, opts.remote, wanted)
			logx.Debugf("notes carry: fetched %d of %d original commit(s) from %s", got, len(wanted), opts.remote)
		}
	}

	derived := carry.Derive(root, index, targets)
	var done []carriedCommit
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

	if len(done) == 0 {
		logx.Infof("nothing to carry: none of the %d commit(s) without a note holds lines that a note credits", len(targets))
		return nil, nil
	}
	verb := "carried"
	if opts.dryRun {
		verb = "would carry"
	}
	for _, c := range done {
		subject := gitx.Run(root, "show", "-s", "--format=%s", c.sha)
		fmt.Printf("%s %s  %d AI line(s) from %d commit(s)  %s\n", verb, shortSha(c.sha), c.lines, c.from, subject)
	}
	if opts.dryRun || opts.noPush {
		return done, nil
	}

	var pushErr error
	for attempt := 0; attempt < carryPushAttempts; attempt++ {
		if pushErr = notes.Push(root, opts.remote); pushErr == nil {
			break
		}
	}
	if pushErr != nil {
		return done, fmt.Errorf("the notes are written here but could not be pushed to %s "+
			"(the job's credentials must be allowed to push refs/notes/posthook): %w", opts.remote, pushErr)
	}
	logx.Infof("pushed refs/notes/posthook to %s", opts.remote)
	return done, nil
}

func shortSha(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

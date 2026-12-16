// Package carry works out the attribution of a commit nobody recorded from
// the notes of the commits whose work it holds.
//
// A commit gets its note on the machine that makes it. A commit made on the
// git host has no such machine: the squash commit of a merge request, the
// commits of a "rebase and merge", a cherry-pick made in the web interface.
// Its lines are the lines of commits that do have notes, the ones on the
// branch that was merged, and `git blame` now puts every one of them on the
// new commit, which has none.
//
// Derive closes that gap, from git and the notes alone. It needs no posthook
// database, so it gives the same answer on the author's machine, on a
// teammate's and in CI. For a commit and a file it adds lines to:
//
//  1. The sources are the commits with a note for that file that are no
//     part of the commit's history, were made before it, and whose change to
//     the file it keeps: more than half of the lines the source adds to the
//     file are lines the commit adds to it too (lines are compared without
//     their whitespace, and a line with no letter or digit in it is not
//     counted). A rebase or a cherry-pick keeps all of its original; a
//     squash keeps most of each commit of the branch, less what later
//     commits of the branch rewrote. A commit that only touches the same
//     file keeps none.
//
//  2. The newest sources are blamed (`git blame`, not looking past the
//     commit's parent). That says, for every line of the file as the branch
//     had it, which commit of the branch introduced it and where, and that
//     commit's note says whether an agent wrote it: exactly what `posthook
//     blame` shows on the branch. It also reaches the earlier commits of the
//     branch, whichever of their lines are left, and follows a merge of the
//     target branch into the branch the way git does.
//
//  3. The file as the branch had it is lined up with the file as the commit
//     has it, and a line the commit adds takes the attribution of the line
//     it lines up with. A line that was changed on the way (a conflict
//     resolved on the server, an edit made while squashing) lines up with
//     nothing and stays unattributed.
//
// Attribute is steps 2 and 3 for any two revisions, with the commits to
// blame given: the lines a branch adds over its merge base, for one.
//
// What the result can be is bounded by what it is made from. A line is
// credited only when it is the same line as one a note credits, in the same
// file, in a commit the new one does not descend from. The commits that
// hold the originals have to be in the repository: a clone made after the
// branch was deleted does not have them until they are fetched. Wanted names
// the ones that are missing, and `posthook notes carry` fetches them.
package carry

import (
	"sort"
	"strconv"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/lineranges"
)

// maxSources bounds, for one commit and one file, the commits with a note
// that are placed in history against the commit, which costs two git calls
// each: the newest of the ones whose change to the file the commit keeps. The
// commits that only share lines with it are bounded by it too. Commits that
// cannot be the commit's original (another file, made later, no line in
// common) are left out before the count, so a file that many commits with
// notes touch takes nothing from another file, nor from another commit. A
// variable so that a test can lower it.
var maxSources = 400

// clockSlack is how much newer than a commit one of its originals may look.
// The original is made on a developer's machine and the commit on the host,
// by two clocks.
const clockSlack = 24 * 60 * 60 // seconds

// Derive returns a note for each of commits that carries the work of commits
// with notes, keyed by commit. A commit that carries none has no entry.
//
// commits are commits without a note of their own; one that has a note is
// skipped. With files, only those files are looked at and the notes hold
// only them: what `posthook blame` of one file needs. For a given commit and
// file the answer is the same with and without the filter.
func Derive(root string, ix *Index, commits []string, files ...string) map[string]*Note {
	out := map[string]*Note{}
	if ix.Len() == 0 || len(commits) == 0 {
		return out
	}
	// With a filter, the notes that name those files come first: when there
	// are none, nothing can be derived and no diff is read.
	var sources []string
	if len(files) > 0 {
		if sources = ix.Mentioning(files); len(sources) == 0 {
			return out
		}
	}
	targets, added, names := targetAdds(root, ix, commits, files)
	if len(names) == 0 {
		return out
	}
	if len(files) == 0 {
		sources = ix.Mentioning(names)
	}
	isTarget := map[string]bool{}
	for _, sha := range targets {
		isTarget[sha] = true
	}
	have := presentCommits(root, sources)
	kept := sources[:0]
	for _, sha := range sources {
		if have[sha] && !isTarget[sha] {
			kept = append(kept, sha)
		}
	}
	sources = kept
	if len(sources) == 0 {
		return out
	}
	sourceAdds := readAdds(root, sources, names)
	// Newest first: when two sources say different things about a line, the
	// later one is the closer to what was merged. Ties go by name, so the
	// order is the same on every machine.
	sort.Slice(sources, func(i, j int) bool {
		a, b := sourceAdds[sources[i]], sourceAdds[sources[j]]
		var at, bt int64
		if a != nil {
			at = a.at
		}
		if b != nil {
			bt = b.at
		}
		if at != bt {
			return at > bt
		}
		return sources[i] < sources[j]
	})
	// What each source adds to each file its note credits, in that order. A
	// file's candidates are its own: they are counted (maxSources) apart
	// from every other file's.
	candidates := map[string][]*candidate{}
	for _, sha := range sources {
		c, note := sourceAdds[sha], ix.Note(sha)
		if c == nil || note == nil {
			continue
		}
		for file, lines := range c.files {
			if len(note.Files[file]) == 0 {
				continue
			}
			cand := &candidate{sha: sha, at: c.at, lines: map[uint64]int{}}
			for _, l := range lines {
				if !l.trivial {
					cand.lines[l.hash]++
					cand.total++
				}
			}
			if cand.total > 0 {
				candidates[file] = append(candidates[file], cand)
			}
		}
	}

	d := &deriver{root: root, ix: ix, ancestor: map[[2]string][2]bool{}}
	for _, sha := range targets {
		c := added[sha]
		if c == nil || len(c.parents) > 1 || len(c.files) == 0 {
			continue
		}
		base := ""
		if len(c.parents) == 1 {
			base = c.parents[0]
		}
		credit := newCredit()
		for _, file := range sortedKeys(c.files) {
			anchors := d.anchors(sha, c.at, c.files[file], candidates[file])
			if len(anchors) > 0 {
				d.attribute(base, sha, file, c.files[file], anchors, credit)
			}
		}
		if note := credit.note(sha); note != nil {
			out[sha] = note
		}
	}
	return out
}

// targetAdds returns the commits among commits a note can be derived for
// (no note of their own, and not where a shallow clone was cut, where a
// commit looks as if it added every line it holds), the lines each adds, and
// the files they add lines to between them. A merge commit is never derived
// for: what it brings in is on the commits it merges.
func targetAdds(root string, ix *Index, commits, files []string) (targets []string, added map[string]*commitAdds, names []string) {
	boundary := ShallowBoundary(root)
	for _, sha := range commits {
		if !ix.Has(sha) && !boundary[sha] {
			targets = append(targets, sha)
		}
	}
	added = readAdds(root, targets, files)
	touched := map[string]bool{}
	for _, sha := range targets {
		if c := added[sha]; c != nil && len(c.parents) < 2 {
			for file := range c.files {
				touched[file] = true
			}
		}
	}
	return targets, added, sortedKeys(touched)
}

// Wanted returns the commits Derive would read for commits that are not in
// the repository: the ones with a note for a file that one of commits adds
// lines to. A clone made after a branch was merged and deleted does not have
// the branch's commits, and nothing can be derived from a commit that is not
// there; these are the ones to fetch by name first. The commits whose notes
// were written last come first.
func Wanted(root string, ix *Index, commits []string) []string {
	if ix.Len() == 0 || len(commits) == 0 {
		return nil
	}
	_, _, names := targetAdds(root, ix, commits, nil)
	if len(names) == 0 {
		return nil
	}
	absent := Missing(root, ix.Mentioning(names))
	written := map[string]string{}
	for _, sha := range absent {
		written[sha] = ix.Note(sha).written()
	}
	sort.SliceStable(absent, func(i, j int) bool {
		if a, b := written[absent[i]], written[absent[j]]; a != b {
			return a > b
		}
		return absent[i] < absent[j]
	})
	return absent
}

// Attribute credits the lines tip adds over base from the blame of anchors:
// revisions whose history, not looking past base, holds the commits with
// notes that the lines come from. With tip itself as the anchor it is the
// attribution of a branch's net change: what a squash of base..tip would be
// credited. commit is the commit the note is for. nil when nothing is
// credited. With files, only those are looked at.
func Attribute(root string, ix *Index, commit, base, tip string, anchors []string, files ...string) *Note {
	if ix.Len() == 0 || len(anchors) == 0 {
		return nil
	}
	added := diffAdds(root, base, tip, files)
	d := &deriver{root: root, ix: ix, ancestor: map[[2]string][2]bool{}}
	credit := newCredit()
	for _, file := range sortedKeys(added) {
		d.attribute(base, tip, file, added[file], anchors, credit)
	}
	return credit.note(commit)
}

// diffAdds returns the lines tip adds over base, per file: the same for a
// file whether files are named or not, as readAdds does it.
func diffAdds(root, base, tip string, files []string) map[string][]addedLine {
	if base == "" || tip == "" {
		return nil
	}
	read := func(files []string) *commitAdds {
		args := []string{"--literal-pathspecs", "-c", "core.quotePath=false", "diff"}
		args = append(append(args, diffOptions...), base, tip, "--")
		args = append(args, files...)
		out, err := gitx.Output(root, args...)
		if err != nil {
			return nil
		}
		// The same reader as for `git log -p`, under one made-up commit.
		return parseAdds(append([]byte("\x00diff 0\n"), out...))["diff"]
	}
	c := read(files)
	if c == nil {
		return nil
	}
	if len(files) > 0 && len(c.arrived) > 0 {
		if whole := read(nil); whole != nil {
			c.settle(whole)
		}
	}
	return c.files
}

// candidate is a commit with a note for a file and the lines it adds to the
// file that count: by fingerprint, how many of each.
type candidate struct {
	sha   string
	at    int64 // committer time
	lines map[uint64]int
	total int
}

type deriver struct {
	root     string
	ix       *Index
	ancestor map[[2]string][2]bool // {a, b} -> {a is an ancestor of b, git could say}
}

// isAncestor reports whether a is an ancestor of b, asking git once per
// pair. known is false when git could not say.
func (d *deriver) isAncestor(a, b string) (is, known bool) {
	key := [2]string{a, b}
	if answer, ok := d.ancestor[key]; ok {
		return answer[0], answer[1]
	}
	is, err := gitx.IsAncestor(d.root, a, b)
	d.ancestor[key] = [2]bool{is, err == nil}
	return is, err == nil
}

// anchors picks the commits to blame for the lines target adds to a file,
// from the commits with a note for the file (candidates, newest first).
//
// First the sources whose change to the file the target keeps (the newest
// of each line of history: blaming it reaches the ones before it). Then the
// commits with a note for the file that were made on top of one of those and
// share lines with the target without keeping most of theirs: the last AI
// commit of a branch whose lines were largely rewritten by hand before the
// merge. They are blamed after the others, for the lines still open.
//
// An original exists before its copy and apart from it. A commit made after
// the target (at, by the committers' clocks, less clockSlack), one the
// target descends from and one that descends from the target are none of
// them what the target was made from, however alike they are.
//
// No more than maxSources candidates are placed in history, and no more than
// that are kept as related: the newest that got that far.
func (d *deriver) anchors(target string, at int64, lines []addedLine, candidates []*candidate) []string {
	mine := map[uint64]int{}
	for _, l := range lines {
		if !l.trivial {
			mine[l.hash]++
		}
	}
	if len(mine) == 0 {
		return nil
	}
	// apart reports that neither of source and target descends from the
	// other. Asked last, of the few sources that get that far, because it
	// costs two git calls for each. A source git cannot place is left out.
	apart := func(source string) bool {
		if is, known := d.isAncestor(source, target); !known || is {
			// The target's own history: the lines it added are blamed on
			// it, and a target that adds them again (a revert of a revert)
			// is not credited with them.
			return false
		}
		is, known := d.isAncestor(target, source)
		return known && !is
	}
	var kept, related []string
	placed := 0
	for _, c := range candidates {
		if c.at > at+clockSlack {
			continue
		}
		shared := 0
		for hash, n := range c.lines {
			shared += min(n, mine[hash])
		}
		switch {
		case shared == 0:
		case shared*2 <= c.total:
			if len(related) < maxSources {
				related = append(related, c.sha)
			}
		case placed < maxSources:
			placed++
			if apart(c.sha) {
				kept = append(kept, c.sha)
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}
	anchors := heads(d.root, kept)
	var later []string
	for _, r := range related {
		for _, a := range anchors {
			if is, known := d.isAncestor(a, r); known && is {
				if apart(r) {
					later = append(later, r)
				}
				break
			}
		}
	}
	return append(anchors, heads(d.root, later)...)
}

// attribute credits the lines tip adds to file (lines) from the blame of
// each anchor in turn. A line is settled by the first anchor that holds it
// as a line of its own range, whether a note credits it there or not: a
// line the branch wrote by hand is not looked for again in another anchor.
func (d *deriver) attribute(base, tip, file string, lines []addedLine, anchors []string, credit *credit) {
	tipHashes, ok := fileHashes(d.root, tip, file)
	if !ok || len(tipHashes) == 0 {
		return
	}
	open := map[int]bool{}
	for _, l := range lines {
		if l.number >= 1 && l.number <= len(tipHashes) {
			open[l.number] = true
		}
	}
	for _, anchor := range anchors {
		if len(open) == 0 {
			return
		}
		blamed, ok := blameRange(d.root, base, anchor, file)
		if !ok || len(blamed) == 0 {
			continue
		}
		var shas []string
		seen := map[string]bool{}
		hashes := make([]uint64, len(blamed))
		for i, b := range blamed {
			hashes[i] = b.hash
			if !b.boundary && !seen[b.sha] {
				seen[b.sha] = true
				shas = append(shas, b.sha)
			}
		}
		d.ix.Load(shas)
		for i, j := range lineranges.AlignHashes(hashes, tipHashes) {
			b := blamed[i]
			if j < 0 || !open[j+1] || b.boundary {
				continue
			}
			delete(open, j+1)
			note := d.ix.Note(b.sha)
			if entry, ok := note.entryAt(b.path, b.orig); ok {
				credit.add(file, j+1, entry, b.sha, note.V)
			}
		}
	}
}

// credit collects the lines a derived note will hold.
type credit struct {
	files   map[string]map[int]Entry
	from    map[string]bool
	version int
}

func newCredit() *credit {
	return &credit{files: map[string]map[int]Entry{}, from: map[string]bool{}, version: 2}
}

func (c *credit) add(file string, number int, entry Entry, from string, version int) {
	if c.files[file] == nil {
		c.files[file] = map[int]Entry{}
	}
	entry.Lines = ""
	c.files[file][number] = entry
	c.from[from] = true
	// A note is as exact as the least exact note it is made from: version 1
	// lists where lines were when they were written, version 2 where they
	// are in the commit.
	if version < c.version {
		c.version = max(version, 1)
	}
}

// note renders what was collected: per file, one entry per run of
// consecutive lines with the same author. nil when nothing was credited.
func (c *credit) note(commit string) *Note {
	if len(c.from) == 0 {
		return nil
	}
	n := &Note{V: c.version, Commit: commit, Files: map[string][]Entry{}, Carried: sortedKeys(c.from)}
	for file, lines := range c.files {
		numbers := make([]int, 0, len(lines))
		for number := range lines {
			numbers = append(numbers, number)
		}
		sort.Ints(numbers)
		for i := 0; i < len(numbers); {
			j := i
			for j+1 < len(numbers) && numbers[j+1] == numbers[j]+1 && lines[numbers[j+1]] == lines[numbers[i]] {
				j++
			}
			entry := lines[numbers[i]]
			entry.Lines = strconv.Itoa(numbers[i])
			if j > i {
				entry.Lines += "-" + strconv.Itoa(numbers[j])
			}
			n.Files[file] = append(n.Files[file], entry)
			i = j + 1
		}
	}
	return n
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

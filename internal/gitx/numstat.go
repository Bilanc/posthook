package gitx

import (
	"strconv"
	"strings"
)

// FileStat is what a commit did to one file, as git counts it.
type FileStat struct {
	// Path is the file's path in the commit. From is the path it had before
	// when the commit renamed it, and empty otherwise.
	Path, From string
	// Added and Removed are line counts. For a renamed file they are the
	// lines that differ from the file under its old name. Both are zero for
	// a binary file.
	Added, Removed int
}

// CommitStats lists the files a commit changed, with the lines it added to
// and removed from each.
//
// Renames are detected, whatever the user's diff.renames says, so that what
// is recorded for a commit does not depend on the machine it was made on: a
// renamed file is one entry, under its new name, and the lines that were
// only moved count neither as added nor as removed. That is also how a git
// host counts the commit.
//
// The list is read NUL-separated (-z). Without it git prints a rename as
// "dir/{old => new}" and puts a name with a non-ASCII letter in quotes with
// its bytes escaped, and neither is a path anything else can be matched to.
func CommitStats(cwd, sha string) ([]FileStat, error) {
	out, err := Output(cwd, "show", "--numstat", "-z", "-M", "--format=", sha)
	if err != nil {
		return nil, err
	}
	return parseNumstatZ(string(out)), nil
}

// parseNumstatZ reads `git show --numstat -z`. An entry is
// "added<TAB>removed<TAB>path<NUL>", and for a rename
// "added<TAB>removed<TAB><NUL>old path<NUL>new path<NUL>". The counts of a
// binary file are "-".
func parseNumstatZ(out string) []FileStat {
	var stats []FileStat
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		// A blank line in front of an entry is skipped, as blank lines were
		// when this list was read line by line.
		cols := strings.SplitN(strings.TrimLeft(fields[i], "\n"), "\t", 3)
		if len(cols) < 3 {
			continue
		}
		var s FileStat
		if cols[0] != "-" {
			s.Added, _ = strconv.Atoi(cols[0])
		}
		if cols[1] != "-" {
			s.Removed, _ = strconv.Atoi(cols[1])
		}
		if s.Path = cols[2]; s.Path == "" {
			// A rename: the two paths are the next two fields.
			if i+2 >= len(fields) || fields[i+2] == "" {
				break
			}
			s.From, s.Path = fields[i+1], fields[i+2]
			i += 2
		}
		stats = append(stats, s)
	}
	return stats
}

package carry

import (
	"bufio"
	"bytes"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/store"
)

// What derivation asks git. Everything here reads; nothing writes.

// maxFileBytes is the largest file whose lines are carried. A larger one is
// left out, as it is when a commit is attributed.
const maxFileBytes = 1 << 20

// addedLine is one line a commit adds to a file: its number in the commit's
// copy of the file and a fingerprint of its text that ignores whitespace.
type addedLine struct {
	number  int
	hash    uint64
	trivial bool // no letter or digit: a blank line, a lone brace
}

// commitAdds is what one commit adds, as `git log -p` shows it.
type commitAdds struct {
	sha     string
	at      int64 // committer time
	parents []string
	files   map[string][]addedLine
	// arrived are the files the diff shows as new under their name: created,
	// or renamed to it from another file of the same diff.
	arrived map[string]bool
}

// settle makes what a diff limited to some files says the commit adds the
// same as what its whole diff says, given the whole diff.
//
// The two differ only for a file that is new under its name. git looks for
// what a new file was renamed from among the files of the diff it is asked
// for. Asked for one name, it finds nothing, and a file the commit renamed
// and edited comes out as added from its first line to its last; asked for
// several, it can pair two of them that the whole diff pairs otherwise. A
// file that was there before under the same name is no part of that, and
// its lines are the same in both.
func (c *commitAdds) settle(whole *commitAdds) {
	for file := range c.arrived {
		if lines, ok := whole.files[file]; ok {
			c.files[file] = lines
		} else {
			delete(c.files, file)
		}
	}
}

// diffOptions fix how git writes the diffs parseAdds reads, whatever the
// machine's configuration says: no context lines, and none between two hunks
// that lie close together either (diff.interHunkContext joins them), the
// a/ and b/ in front of file names (diff.noprefix, diff.mnemonicPrefix,
// diff.srcPrefix and diff.dstPrefix change them), no colour, and the file's
// own text, not what an external tool or a textconv filter makes of it.
// Renames are followed (-M) as `git blame` follows them.
var diffOptions = []string{
	"--unified=0", "--inter-hunk-context=0", "--src-prefix=a/", "--dst-prefix=b/",
	"-M", "--no-color", "--no-ext-diff", "--no-textconv",
}

var hunkRE = regexp.MustCompile(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// readAdds returns the lines each of shas adds, limited to files when any
// are named. A commit git does not have is left out. A merge adds nothing
// here: its lines came in with its parents.
//
// What a commit adds to a file is the same whether files are named or not
// (settle): the commits in which a named file is new under its name are read
// a second time, whole. There are few of those, a file is not created often.
func readAdds(root string, shas, files []string) map[string]*commitAdds {
	adds := logAdds(root, shas, files)
	if len(files) == 0 {
		return adds
	}
	var again []string
	for _, sha := range shas {
		// A commit without a parent deletes nothing a file could have been
		// renamed from.
		if c := adds[sha]; c != nil && len(c.arrived) > 0 && len(c.parents) > 0 {
			again = append(again, sha)
		}
	}
	whole := logAdds(root, again, nil)
	for _, sha := range again {
		if w := whole[sha]; w != nil {
			adds[sha].settle(w)
		}
	}
	return adds
}

// logAdds is readAdds as git answers it in one call: for the files named,
// each commit's diff of those files alone.
func logAdds(root string, shas, files []string) map[string]*commitAdds {
	if len(shas) == 0 {
		return nil
	}
	var stdin strings.Builder
	for _, sha := range shas {
		stdin.WriteString(sha + "\n")
	}
	if len(files) > 0 {
		stdin.WriteString("--\n")
		for _, file := range files {
			if !strings.ContainsAny(file, "\n\x00") {
				stdin.WriteString(file + "\n")
			}
		}
	}
	// Revisions and paths go in on stdin so that their number is not limited
	// by the command line. log.follow is turned off: with it, a log of one
	// path (one file of a commit, for `posthook blame`) reads the commits
	// under the names the file had before, and no longer says what the same
	// log of several paths says.
	args := []string{"--literal-pathspecs", "-c", "core.quotePath=false", "-c", "log.follow=false",
		"log", "--ignore-missing", "--no-walk=unsorted", "--root", "--format=%x00%H %ct %P", "-p"}
	args = append(append(args, diffOptions...), "--stdin")
	out, err := gitx.OutputWithInput(root, stdin.String(), args...)
	if err != nil {
		return nil
	}
	return parseAdds(out)
}

// parseAdds reads `git log --format=%x00%H %ct %P -p` (diffOptions).
//
// A file's lines come after its "+++ " line. Before that, "--- /dev/null"
// says the file was not there, and "rename to" that it had another name.
//
// A hunk's lines are counted off from its header, so a line of content that
// happens to look like a header ("+++ b/x" is how the added line "++ b/x"
// prints) is never taken for one. diffOptions ask for hunks without context;
// a context line is counted all the same, as a line of both sides, so the
// lines added after it keep their numbers.
func parseAdds(out []byte) map[string]*commitAdds {
	adds := map[string]*commitAdds{}
	var cur *commitAdds
	file, created := "", false // created: the file was not there before
	oldLeft, newLeft, number := 0, 0, 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "\x00"):
			fields := strings.Fields(line[1:])
			if len(fields) < 2 {
				cur = nil
				continue
			}
			cur = &commitAdds{sha: fields[0], parents: fields[2:], files: map[string][]addedLine{}, arrived: map[string]bool{}}
			cur.at, _ = strconv.ParseInt(fields[1], 10, 64)
			adds[cur.sha] = cur
			file, created, oldLeft, newLeft = "", false, 0, 0
		case cur == nil:
		case oldLeft > 0 && strings.HasPrefix(line, "-"):
			oldLeft--
		case newLeft > 0 && strings.HasPrefix(line, "+"):
			if file != "" {
				text := line[1:]
				cur.files[file] = append(cur.files[file], addedLine{number: number, hash: store.NormHash(text), trivial: store.Trivial(text)})
			}
			number++
			newLeft--
		case oldLeft > 0 && newLeft > 0 && (line == "" || strings.HasPrefix(line, " ")):
			// Context, which both sides have. A blank one can come with
			// nothing in front of it (diff.suppressBlankEmpty).
			oldLeft--
			newLeft--
			number++
		case strings.HasPrefix(line, "diff --git "):
			file, created, oldLeft, newLeft = "", false, 0, 0
		case strings.HasPrefix(line, "rename to "):
			cur.arrived[plainPath(line[len("rename to "):])] = true
		case line == "--- /dev/null":
			created = true
		case strings.HasPrefix(line, "+++ "):
			if file = diffPath(line[4:]); file != "" && created {
				cur.arrived[file] = true
			}
		case strings.HasPrefix(line, "@@"):
			m := hunkRE.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			oldLeft, newLeft = 1, 1
			if m[1] != "" {
				oldLeft, _ = strconv.Atoi(m[1])
			}
			number, _ = strconv.Atoi(m[2])
			if m[3] != "" {
				newLeft, _ = strconv.Atoi(m[3])
			}
		}
	}
	return adds
}

// diffPath reads the file a "+++ " line names: "b/<path>", quoted when the
// path has characters git escapes, "/dev/null" for a file that is deleted.
// Empty when there is no file to name.
func diffPath(spec string) string {
	if strings.HasPrefix(spec, `"`) {
		// git ends a quoted name at the closing quote; what follows is not
		// part of it.
		end := strings.LastIndex(spec, `"`)
		unquoted, err := strconv.Unquote(spec[:end+1])
		if err != nil {
			return ""
		}
		spec = unquoted
	} else {
		// A name with a space in it is followed by a tab.
		spec = strings.TrimSuffix(spec, "\t")
	}
	path, ok := strings.CutPrefix(spec, "b/")
	if !ok {
		return ""
	}
	return path
}

// blamedLine is one line of a file as `git blame` accounts for it: the
// commit that introduced it, the line's number in that commit and the file's
// name there. boundary marks a line that is older than the range blamed.
type blamedLine struct {
	sha      string
	orig     int
	path     string
	boundary bool
	hash     uint64
}

var blameHeaderRE = regexp.MustCompile(`^([0-9a-f]{40,64}) (\d+) (\d+)(?: \d+)?$`)

// blameRange blames file as it is in tip, not looking past base: a line
// that base's history already has comes back as a boundary line. An empty
// base blames the whole history. ok is false when git cannot blame the file
// (tip does not have it).
func blameRange(root, base, tip, file string) (lines []blamedLine, ok bool) {
	args := []string{"-c", "core.quotePath=false", "blame", "--porcelain"}
	if base != "" {
		args = append(args, "^"+base)
	}
	args = append(args, tip, "--", file)
	out, err := gitx.Output(root, args...)
	if err != nil {
		return nil, false
	}
	type commitInfo struct {
		path     string
		boundary bool
	}
	info := map[string]*commitInfo{}
	rows := strings.Split(string(out), "\n")
	for i := 0; i < len(rows); i++ {
		m := blameHeaderRE.FindStringSubmatch(rows[i])
		if m == nil {
			continue
		}
		sha := m[1]
		orig, _ := strconv.Atoi(m[2])
		ci := info[sha]
		if ci == nil {
			ci = &commitInfo{}
			info[sha] = ci
		}
		for i++; i < len(rows) && !strings.HasPrefix(rows[i], "\t"); i++ {
			key, value, _ := strings.Cut(rows[i], " ")
			switch key {
			case "boundary":
				ci.boundary = true
			case "filename":
				ci.path = plainPath(value)
			}
		}
		if i >= len(rows) {
			break
		}
		lines = append(lines, blamedLine{sha: sha, orig: orig, path: ci.path, boundary: ci.boundary,
			hash: store.NormHash(rows[i][1:])})
	}
	return lines, true
}

// plainPath reads a file's name where git prints nothing but the name: the
// "filename" of `git blame --porcelain`, the "rename to" of a diff. It is the
// name as it is, or in quotes with its bytes escaped the way C escapes them
// when git finds something in it to escape (a quote, a tab, and under
// core.quotePath every byte that is not ASCII).
func plainPath(name string) string {
	if strings.HasPrefix(name, `"`) {
		if unquoted, err := strconv.Unquote(name); err == nil {
			return unquoted
		}
	}
	return name
}

// fileHashes returns the fingerprint of every line of file as it is in rev.
// ok is false when rev does not have the file or it is too large to carry.
func fileHashes(root, rev, file string) (hashes []uint64, ok bool) {
	if strings.ContainsAny(file, "\n\x00") {
		return nil, false
	}
	spec := rev + ":" + file
	body, found := catObjects(root, []string{spec})[spec]
	if !found || len(body) > maxFileBytes {
		return nil, false
	}
	text := strings.TrimSuffix(string(body), "\n")
	if text == "" {
		return nil, true
	}
	for _, line := range strings.Split(text, "\n") {
		hashes = append(hashes, store.NormHash(line))
	}
	return hashes, true
}

// catObjects returns the content of each named object (an id, or
// "<rev>:<path>") in one git call. An object git does not have is left out.
func catObjects(root string, names []string) map[string][]byte {
	out := map[string][]byte{}
	if len(names) == 0 {
		return out
	}
	raw, err := gitx.OutputWithInput(root, strings.Join(names, "\n")+"\n", "cat-file", "--batch")
	if err != nil {
		return out
	}
	// One answer per name, in order: "<id> <type> <size>\n<content>\n", or
	// "<name> missing\n".
	for _, name := range names {
		nl := bytes.IndexByte(raw, '\n')
		if nl < 0 {
			break
		}
		header := string(raw[:nl])
		raw = raw[nl+1:]
		fields := strings.Fields(header)
		if strings.HasSuffix(header, " missing") || len(fields) != 3 {
			continue
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size > len(raw) {
			break
		}
		out[name] = raw[:size]
		raw = raw[size:]
		if len(raw) > 0 && raw[0] == '\n' {
			raw = raw[1:]
		}
	}
	return out
}

// presentCommits returns those of shas the repository has, in one git call.
func presentCommits(root string, shas []string) map[string]bool {
	have := map[string]bool{}
	if len(shas) == 0 {
		return have
	}
	out, err := gitx.OutputWithInput(root, strings.Join(shas, "\n")+"\n", "cat-file", "--batch-check")
	if err != nil {
		return have
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[1] == "commit" {
			have[fields[0]] = true
		}
	}
	return have
}

// Missing returns those of shas the repository does not have.
func Missing(root string, shas []string) []string {
	have := presentCommits(root, shas)
	var out []string
	for _, sha := range shas {
		if !have[sha] {
			out = append(out, sha)
		}
	}
	return out
}

// heads returns those of shas that none of the others descends from: the
// newest commit of each line of history among them. Input order is kept.
func heads(root string, shas []string) []string {
	if len(shas) < 2 {
		return shas
	}
	out, err := gitx.Output(root, append([]string{"merge-base", "--independent"}, shas...)...)
	if err != nil {
		return shas
	}
	independent := map[string]bool{}
	for _, sha := range strings.Fields(string(out)) {
		independent[sha] = true
	}
	var kept []string
	for _, sha := range shas {
		if independent[sha] {
			kept = append(kept, sha)
		}
	}
	if len(kept) == 0 {
		return shas
	}
	return kept
}

// ShallowBoundary returns the commits a shallow clone's history stops at.
// Such a commit's parents are missing, so git shows it as adding every line
// of every file, and nothing can be said about what it really added.
func ShallowBoundary(root string) map[string]bool {
	boundary := map[string]bool{}
	if gitx.Run(root, "rev-parse", "--is-shallow-repository") != "true" {
		return boundary
	}
	path := gitx.Run(root, "rev-parse", "--path-format=absolute", "--git-path", "shallow")
	if path == "" {
		return boundary
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return boundary
	}
	for _, sha := range strings.Fields(string(data)) {
		boundary[sha] = true
	}
	return boundary
}

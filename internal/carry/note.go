package carry

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/notes"
	"github.com/bilanc/posthook/internal/paths"
)

// Entry is one run of AI-written lines in a note: the lines, in the line
// numbers of the commit the note is on, and who wrote them.
type Entry struct {
	Lines   string `json:"lines"`
	Agent   string `json:"agent"`
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
	TS      string `json:"ts"`
}

// Note is the body of an attribution note (refs/notes/posthook).
//
// Carried is set on a note that was derived (Derive) and names the commits
// whose notes its lines come from. A note written for a commit as it was
// recorded has none. Readers that do not know the field ignore it, so a
// derived note reads like any other.
type Note struct {
	V       int                `json:"v"`
	Commit  string             `json:"commit"`
	Files   map[string][]Entry `json:"files"`
	Carried []string           `json:"carried,omitempty"`
}

// Derived reports whether the note was worked out from other commits' notes.
func (n *Note) Derived() bool { return n != nil && len(n.Carried) > 0 }

// Lines counts the lines the note credits.
func (n *Note) Lines() int {
	if n == nil {
		return 0
	}
	total := 0
	for _, entries := range n.Files {
		for _, e := range entries {
			if first, last, ok := ParseRange(e.Lines); ok {
				total += last - first + 1
			}
		}
	}
	return total
}

// written is when the newest of the note's lines was written, in UTC and in
// a form that sorts as text. Empty when the note gives no time it can read.
func (n *Note) written() string {
	if n == nil {
		return ""
	}
	var newest time.Time
	for _, entries := range n.Files {
		for _, e := range entries {
			if at, err := time.Parse(time.RFC3339, e.TS); err == nil && at.After(newest) {
				newest = at
			}
		}
	}
	if newest.IsZero() {
		return ""
	}
	return newest.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// entryAt returns the entry that credits line number in file, the last one
// listed when several do.
func (n *Note) entryAt(file string, number int) (Entry, bool) {
	if n == nil {
		return Entry{}, false
	}
	entries := n.Files[file]
	for i := len(entries) - 1; i >= 0; i-- {
		if first, last, ok := ParseRange(entries[i].Lines); ok && first <= number && number <= last {
			return entries[i], true
		}
	}
	return Entry{}, false
}

var rangeRE = regexp.MustCompile(`^(\d+)(?:-(\d+))?$`)

// ParseRange reads a note entry's "a-b" or "a".
func ParseRange(spec string) (first, last int, ok bool) {
	m := rangeRE.FindStringSubmatch(spec)
	if m == nil {
		return 0, 0, false
	}
	first, _ = strconv.Atoi(m[1])
	last = first
	if m[2] != "" {
		last, _ = strconv.Atoi(m[2])
	}
	return first, last, last >= first
}

// Encode renders the note as it is stored. The output is the same for the
// same note wherever it is produced (map keys are sorted), so two machines
// that derive a note for one commit write the same blob and their notes refs
// merge without a conflict.
func (n *Note) Encode() ([]byte, error) { return json.Marshal(n) }

// Index is the attribution notes of a repository: which commits have one,
// and what it says.
//
// It reads the local notes ref and the tracking ref that a plain `git fetch`
// fills, the local one first, as `posthook blame` always has. A note is read
// by the name of the commit it is on, whether or not the repository still
// has that commit: the note of a branch that was squashed on the server and
// deleted is exactly what a derived note is made from.
type Index struct {
	root  string
	refs  []string          // the notes refs that exist, local first
	blobs map[string]string // commit -> note blob, the local ref's when both have one
	notes map[string]*Note  // parsed notes, nil for one that is not a note of ours
}

// LoadIndex lists the notes of the repository at root. Two git calls.
func LoadIndex(root string) *Index {
	ix := &Index{root: root, blobs: map[string]string{}, notes: map[string]*Note{}}
	for _, ref := range []string{paths.NotesRef, notes.TrackingRef} {
		out, err := gitx.Output(root, "notes", "--ref="+ref, "list")
		if err != nil {
			continue
		}
		ix.refs = append(ix.refs, ref)
		for _, line := range strings.Split(string(out), "\n") {
			blob, commit, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			if _, have := ix.blobs[commit]; !have {
				ix.blobs[commit] = blob
			}
		}
	}
	return ix
}

// Len is the number of commits with a note.
func (ix *Index) Len() int {
	if ix == nil {
		return 0
	}
	return len(ix.blobs)
}

// Has reports whether the commit has a note.
func (ix *Index) Has(sha string) bool {
	if ix == nil {
		return false
	}
	_, ok := ix.blobs[sha]
	return ok
}

// Commits returns every commit with a note, sorted.
func (ix *Index) Commits() []string {
	if ix == nil {
		return nil
	}
	out := make([]string, 0, len(ix.blobs))
	for sha := range ix.blobs {
		out = append(out, sha)
	}
	sort.Strings(out)
	return out
}

// Note returns the commit's note, nil when it has none or it does not parse.
func (ix *Index) Note(sha string) *Note {
	if !ix.Has(sha) {
		return nil
	}
	ix.Load([]string{sha})
	return ix.notes[sha]
}

// Load reads the notes of the named commits in one git call, so the Note
// calls that follow cost nothing.
func (ix *Index) Load(shas []string) {
	if ix == nil {
		return
	}
	var want, blobs []string
	for _, sha := range shas {
		if _, done := ix.notes[sha]; done {
			continue
		}
		if blob, ok := ix.blobs[sha]; ok {
			want = append(want, sha)
			blobs = append(blobs, blob)
		}
	}
	if len(want) == 0 {
		return
	}
	bodies := catObjects(ix.root, blobs)
	for i, sha := range want {
		var n Note
		if body, ok := bodies[blobs[i]]; ok && json.Unmarshal(body, &n) == nil && n.Files != nil {
			ix.notes[sha] = &n
		} else {
			ix.notes[sha] = nil
		}
	}
}

// Mentioning returns the commits whose note credits lines in one of files,
// sorted. The notes are searched where they are (`git grep` over the notes
// tree, one call per ref) and only the ones that match are read, so the cost
// does not grow with what the other notes say.
func (ix *Index) Mentioning(files []string) []string {
	if ix.Len() == 0 || len(files) == 0 {
		return nil
	}
	// A note names a file as a JSON object key: the path as json.Marshal
	// writes it, then a colon.
	var patterns strings.Builder
	wanted := map[string]bool{}
	for _, file := range files {
		if strings.ContainsAny(file, "\n\x00") || wanted[file] {
			continue
		}
		key, err := json.Marshal(file)
		if err != nil {
			continue
		}
		wanted[file] = true
		patterns.Write(key)
		patterns.WriteString(":\n")
	}
	if len(wanted) == 0 {
		return nil
	}
	found := map[string]bool{}
	for _, ref := range ix.refs {
		// git grep exits 1 when nothing matches, which is not a failure.
		out, _ := gitx.OutputWithInput(ix.root, patterns.String(),
			"grep", "--no-color", "-l", "-F", "-f", "-", ref, "--")
		for _, line := range strings.Split(string(out), "\n") {
			// "<ref>:<the commit's name, cut by slashes as the notes tree
			// fans out>"
			path, ok := strings.CutPrefix(strings.TrimSpace(line), ref+":")
			if !ok {
				continue
			}
			if sha := strings.ReplaceAll(path, "/", ""); ix.Has(sha) {
				found[sha] = true
			}
		}
	}
	shas := make([]string, 0, len(found))
	for sha := range found {
		shas = append(shas, sha)
	}
	sort.Strings(shas)
	ix.Load(shas)
	// The search is by text; what counts is what the note says.
	var out []string
	for _, sha := range shas {
		n := ix.notes[sha]
		if n == nil {
			continue
		}
		for file := range n.Files {
			if wanted[file] && len(n.Files[file]) > 0 {
				out = append(out, sha)
				break
			}
		}
	}
	return out
}

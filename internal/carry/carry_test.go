package carry

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/paths"
)

// These tests build real repositories with plain git: a branch whose commits
// have notes, then the commit a git host would make from it (a squash merge,
// a rebase merge, a cherry-pick), and check the note Derive works out for
// that commit, line by line. No posthook database is involved, as none is in
// CI.

type testRepo struct {
	t   *testing.T
	dir string
}

// isolate keeps git away from the machine's own configuration and from a
// git shadow on PATH.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("POSTHOOK_BYPASS", "1")
	return home
}

func newRepo(t *testing.T) *testRepo {
	t.Helper()
	home := isolate(t)
	r := &testRepo{t: t, dir: filepath.Join(home, "repo")}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "--initial-branch=main")
	r.git("config", "user.email", "dev@example.com")
	r.git("config", "user.name", "Dev")
	return r
}

func (r *testRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *testRepo) write(rel string, lines ...string) {
	r.t.Helper()
	path := filepath.Join(r.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit(message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "-m", message)
	return r.git("rev-parse", "HEAD")
}

// gitAt runs git with the clock set, for a commit that has to be older or
// newer than the ones around it.
func (r *testRepo) gitAt(at time.Time, args ...string) string {
	r.t.Helper()
	stamp := at.Format(time.RFC3339)
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// note writes a note for sha as posthook writes one: the given lines of the
// given files, all by one session. spec is "file:1-4,7 other:2".
func (r *testRepo) note(sha, session, spec string) {
	r.t.Helper()
	n := Note{V: 2, Commit: sha, Files: map[string][]Entry{}}
	for _, part := range strings.Fields(spec) {
		file, ranges, _ := strings.Cut(part, ":")
		for _, lines := range strings.Split(ranges, ",") {
			n.Files[file] = append(n.Files[file], Entry{Lines: lines, Agent: "claude-code", Session: session, Model: "claude-x", TS: "2026-11-27T10:00:00Z"})
		}
	}
	body, err := json.Marshal(n)
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "add", "-f", "-F", "-", sha)
	cmd.Dir = r.dir
	cmd.Stdin = strings.NewReader(string(body))
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git notes add: %v: %s", err, out)
	}
}

// squash makes the commit a host's "squash and merge" makes: the branch's
// changes as one commit on main, by someone else.
func (r *testRepo) squash(branch string) string {
	r.t.Helper()
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--squash", branch)
	r.git("-c", "user.name=Host", "-c", "user.email=host@example.com", "commit", "-q", "-m", "squash "+branch)
	return r.git("rev-parse", "HEAD")
}

// pick makes the commit a host's cherry-pick or "rebase and merge" makes of
// one commit: the same change on top of main, under a new name.
func (r *testRepo) pick(sha string) string {
	r.t.Helper()
	r.git("checkout", "-q", "main")
	r.git("-c", "user.name=Host", "-c", "user.email=host@example.com", "cherry-pick", sha)
	return r.git("rev-parse", "HEAD")
}

// derived runs Derive for the commits and flattens each note to
// "file:line=session" strings, so a test can state exactly which lines are
// whose.
func (r *testRepo) derived(commits []string, files ...string) map[string][]string {
	r.t.Helper()
	out := map[string][]string{}
	for sha, n := range Derive(r.dir, LoadIndex(r.dir), commits, files...) {
		if n.Commit != sha {
			r.t.Errorf("note for %s says commit %s", sha[:7], n.Commit)
		}
		out[sha] = flatten(n)
	}
	return out
}

func flatten(n *Note) []string {
	var out []string
	for file, entries := range n.Files {
		for _, e := range entries {
			first, last, ok := ParseRange(e.Lines)
			if !ok {
				out = append(out, file+":?"+e.Lines)
				continue
			}
			for line := first; line <= last; line++ {
				out = append(out, fmt.Sprintf("%s:%d=%s", file, line, e.Session))
			}
		}
	}
	sort.Strings(out)
	return out
}

// want builds the flattened form: want("s1", "f.txt", 7, 8, 10).
func want(session, file string, lines ...int) []string {
	var out []string
	for _, line := range lines {
		out = append(out, fmt.Sprintf("%s:%d=%s", file, line, session))
	}
	sort.Strings(out)
	return out
}

func join(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	sort.Strings(out)
	return out
}

func (r *testRepo) expect(what string, got, wanted []string) {
	r.t.Helper()
	if len(got) == 0 && len(wanted) == 0 {
		return
	}
	if !reflect.DeepEqual(got, wanted) {
		r.t.Errorf("%s:\n got  %v\n want %v", what, got, wanted)
	}
}

var base = []string{"alpha one", "beta two", "gamma three", "delta four", "epsilon five"}

func with(lines []string, more ...string) []string {
	return append(append([]string{}, lines...), more...)
}

func TestSquashMerge(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	// The branch: an agent adds six lines, then the engineer rewrites one of
	// them and adds one of their own.
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", with(base, "agent one", "agent two", "agent three", "agent four", "agent five", "agent six")...)
	s1 := r.commit("agent work")
	r.note(s1, "s1", "f.txt:6-11")
	r.write("f.txt", with(base, "agent one", "agent two", "THREE, by hand", "agent four", "agent five", "agent six", "added by hand")...)
	r.commit("hand fixes")

	// main moves on under it: a new first line, so every line number shifts.
	r.git("checkout", "-q", "main")
	r.write("f.txt", with([]string{"main moved on"}, base...)...)
	r.commit("main moves")

	squash := r.squash("feature")
	if LoadIndex(r.dir).Has(squash) {
		t.Fatal("test setup: the squash commit already has a note")
	}
	got := r.derived([]string{squash})
	// f.txt on main: 1 "main moved on", 2-6 the base, 7-8 agent, 9 by hand,
	// 10-12 agent, 13 by hand.
	r.expect("squash commit", got[squash], want("s1", "f.txt", 7, 8, 10, 11, 12))

	n := Derive(r.dir, LoadIndex(r.dir), []string{squash})[squash]
	if n == nil {
		t.Fatal("no note derived")
	}
	if !n.Derived() || !reflect.DeepEqual(n.Carried, []string{s1}) {
		t.Errorf("derived note names %v as its origin, want %v", n.Carried, []string{s1})
	}
	if n.V != 2 {
		t.Errorf("note version %d, want 2: it is made from an exact note", n.V)
	}
	var ranges []string
	for _, e := range n.Files["f.txt"] {
		ranges = append(ranges, e.Lines)
		if e.Agent != "claude-code" || e.Model != "claude-x" || e.TS != "2026-11-27T10:00:00Z" {
			t.Errorf("entry does not carry its origin's author: %+v", e)
		}
	}
	if strings.Join(ranges, ",") != "7-8,10-12" {
		t.Errorf("ranges %v, want 7-8 and 10-12", ranges)
	}
}

func TestRebaseMergeRewritesEveryCommit(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	// Both commits of the branch add to f.txt, so the second one's copy of
	// the file holds the first one's lines too.
	r.git("checkout", "-q", "-b", "feature")
	r.write("p.txt", "price one", "price two", "price three", "price four")
	r.write("f.txt", with(base, "early one", "early two")...)
	s1 := r.commit("add p, start on f")
	r.note(s1, "s1", "p.txt:1-4 f.txt:6-7")
	r.write("f.txt", with(base, "early one", "early two", "stock one", "by hand in the same commit", "stock two", "stock three")...)
	s2 := r.commit("extend f")
	r.note(s2, "s2", "f.txt:8,10-11")

	r.git("checkout", "-q", "main")
	r.write("f.txt", with([]string{"main moved on", "twice"}, base...)...)
	r.commit("main moves")

	// "Rebase and merge": each commit of the branch again, on the new main.
	t1 := r.pick(s1)
	t2 := r.pick(s2)
	if t1 == s1 || t2 == s2 {
		t.Fatal("test setup: the rebase did not rewrite the commits")
	}
	got := r.derived([]string{t1, t2})
	// Two lines further down than on the branch, and each commit only the
	// lines it adds itself.
	r.expect("first rebased commit", got[t1], join(want("s1", "p.txt", 1, 2, 3, 4), want("s1", "f.txt", 8, 9)))
	r.expect("second rebased commit", got[t2], want("s2", "f.txt", 10, 12, 13))
}

func TestCherryPick(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	// A long-lived branch: hand work, then the agent's commit, then more
	// work on top that changes one of the agent's lines.
	r.git("checkout", "-q", "-b", "develop")
	r.write("other.txt", "unrelated")
	r.commit("hand work")
	r.write("f.txt", "alpha one", "beta two", "fix one", "fix two", "fix three", "gamma three", "delta four", "epsilon five")
	fix := r.commit("the fix")
	r.note(fix, "s-fix", "f.txt:3-5")
	r.write("f.txt", "alpha one", "beta two", "fix one", "fix two, reworked later", "fix three", "gamma three", "delta four", "epsilon five", "later one", "later two")
	later := r.commit("later work")
	r.note(later, "s-later", "f.txt:4,9-10")

	r.git("checkout", "-q", "main")
	r.write("f.txt", with([]string{"main moved on"}, base...)...)
	r.commit("main moves")
	picked := r.pick(fix)

	got := r.derived([]string{picked})
	// All three lines of the fix, as it was picked: the later rework on
	// develop is not on main and takes nothing away.
	r.expect("cherry-pick", got[picked], want("s-fix", "f.txt", 4, 5, 6))
}

func TestSquashOfABranchThatMergedMain(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", "alpha one", "beta two", "agent one", "agent two", "gamma three", "delta four", "epsilon five")
	s1 := r.commit("agent, first")
	r.note(s1, "s1", "f.txt:3-4")

	// main changes the same file at both ends, with a note of its own for a
	// line an agent wrote there.
	r.git("checkout", "-q", "main")
	r.write("f.txt", with(with([]string{"main head, by an agent"}, base...), "main tail")...)
	m1 := r.commit("main moves")
	r.note(m1, "s-main", "f.txt:1")

	// The branch merges main in and the agent goes on.
	r.git("checkout", "-q", "feature")
	r.git("merge", "-q", "--no-edit", "main")
	r.write("f.txt", "main head, by an agent", "alpha one", "beta two", "agent one", "agent two", "gamma three", "agent three", "delta four", "epsilon five", "main tail", "agent four")
	s2 := r.commit("agent, second")
	r.note(s2, "s2", "f.txt:7,11")

	squash := r.squash("feature")
	got := r.derived([]string{squash})
	// The squash adds lines 4-5 (first commit), 7 and 11 (second). Line 1 is
	// main's own and stays with the commit that has it.
	r.expect("squash commit", got[squash], join(want("s1", "f.txt", 4, 5), want("s2", "f.txt", 7, 11)))

	n := Derive(r.dir, LoadIndex(r.dir), []string{squash})[squash]
	if n == nil || !reflect.DeepEqual(n.Carried, sorted(s1, s2)) {
		t.Errorf("derived from %v, want the two branch commits", n)
	}
}

func TestSquashKeepsWhatIsLeftOfEarlierCommits(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	// The agent writes ten lines, then rewrites seven of them in a second
	// session. Less than half of the first commit is left, and what is left
	// is still the first session's.
	r.git("checkout", "-q", "-b", "feature")
	var first, second []string
	for i := 1; i <= 10; i++ {
		first = append(first, fmt.Sprintf("draft line %d", i))
		if i <= 7 {
			second = append(second, fmt.Sprintf("final line %d", i))
		} else {
			second = append(second, fmt.Sprintf("draft line %d", i))
		}
	}
	r.write("f.txt", with(base, first...)...)
	s1 := r.commit("draft")
	r.note(s1, "s1", "f.txt:6-15")
	r.write("f.txt", with(base, second...)...)
	s2 := r.commit("final")
	r.note(s2, "s2", "f.txt:6-12")

	squash := r.squash("feature")
	got := r.derived([]string{squash})
	r.expect("squash commit", got[squash], join(want("s2", "f.txt", 6, 7, 8, 9, 10, 11, 12), want("s1", "f.txt", 13, 14, 15)))
}

func TestSquashAfterTheLastAgentCommitWasReworked(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	r.git("checkout", "-q", "-b", "feature")
	var one, two, reworked []string
	for i := 1; i <= 6; i++ {
		one = append(one, fmt.Sprintf("first part %d", i))
	}
	for i := 1; i <= 10; i++ {
		two = append(two, fmt.Sprintf("second part %d", i))
		if i <= 6 {
			reworked = append(reworked, fmt.Sprintf("second part %d, by hand", i))
		} else {
			reworked = append(reworked, fmt.Sprintf("second part %d", i))
		}
	}
	r.write("f.txt", with(base, one...)...)
	s1 := r.commit("first part")
	r.note(s1, "s1", "f.txt:6-11")
	r.write("f.txt", with(with(base, one...), two...)...)
	s2 := r.commit("second part")
	r.note(s2, "s2", "f.txt:12-21")
	// The engineer rewrites six of the second commit's ten lines.
	r.write("f.txt", with(with(base, one...), reworked...)...)
	r.commit("rework by hand")

	squash := r.squash("feature")
	got := r.derived([]string{squash})
	// The first commit is kept whole. The second keeps four of ten lines,
	// too few to be recognised on its own, but it was made on top of the
	// first and those four are still its lines.
	r.expect("squash commit", got[squash], join(want("s1", "f.txt", 6, 7, 8, 9, 10, 11), want("s2", "f.txt", 18, 19, 20, 21)))
}

func TestNothingIsDerivedFromUnrelatedOrEarlierCommits(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", "func a() {", "\treturn nil", "}")
	r.commit("init")

	// An agent's commit on main itself, with a note.
	r.write("f.txt", "func a() {", "\treturn nil", "}", "", "func agent() {", "\tlog.Print(1)", "\treturn nil", "}")
	onMain := r.commit("agent on main")
	r.note(onMain, "s-main", "f.txt:4-8")

	// A branch that is never merged: an agent adds a function to the file.
	r.git("checkout", "-q", "-b", "abandoned")
	r.write("f.txt", "func a() {", "\treturn nil", "}", "", "func agent() {", "\tlog.Print(1)", "\treturn nil", "}", "",
		"func abandoned() {", "\tx := compute()", "\ty := x * 2", "\tlog.Print(y)", "\treturn nil", "}")
	abandoned := r.commit("abandoned work")
	r.note(abandoned, "s-abandoned", "f.txt:9-15")

	// On main, someone writes another function by hand in the same place.
	// It shares a blank line, braces and one statement with the abandoned
	// one.
	r.git("checkout", "-q", "main")
	r.write("f.txt", "func a() {", "\treturn nil", "}", "", "func agent() {", "\tlog.Print(1)", "\treturn nil", "}", "",
		"func byHand() {", "\tz := other()", "\tlog.Print(z)", "\treturn nil", "}")
	byHand := r.commit("hand work")

	// And later takes the agent's function out and puts it back: lines the
	// history already has.
	r.write("f.txt", "func a() {", "\treturn nil", "}", "",
		"func byHand() {", "\tz := other()", "\tlog.Print(z)", "\treturn nil", "}")
	r.commit("remove agent()")
	r.write("f.txt", "func a() {", "\treturn nil", "}", "", "func agent() {", "\tlog.Print(1)", "\treturn nil", "}", "",
		"func byHand() {", "\tz := other()", "\tlog.Print(z)", "\treturn nil", "}")
	restored := r.commit("restore agent()")

	got := r.derived([]string{byHand, restored})
	r.expect("a commit that only touches the same file", got[byHand], nil)
	r.expect("a commit that adds its own history's lines again", got[restored], nil)
}

// A commit can carry a branch and also put back lines its own history once
// had: a conflict resolved by hand. The lines it carries are credited; the
// ones its history already counted are not, though the branch still holds
// them and a note credits them there.
func TestLinesTheTargetsOwnHistoryHadAreNotCredited(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")
	r.write("f.txt", with(base, "old agent one", "old agent two", "old agent three")...)
	old := r.commit("agent on main")
	r.note(old, "s-old", "f.txt:6-8")

	// The branch leaves main here, with the old lines in its copy.
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", with(base, "old agent one", "old agent two", "old agent three", "new agent one", "new agent two", "new agent three")...)
	s1 := r.commit("agent on the branch")
	r.note(s1, "s1", "f.txt:9-11")

	// main takes the old lines out.
	r.git("checkout", "-q", "main")
	r.write("f.txt", base...)
	r.commit("remove the old lines")

	// The merge is made by hand and keeps the branch's copy whole: the old
	// lines are back, next to the new ones.
	r.write("f.txt", with(base, "old agent one", "old agent two", "old agent three", "new agent one", "new agent two", "new agent three")...)
	merged := r.commit("merge by hand")

	got := r.derived([]string{merged})
	r.expect("merge by hand", got[merged], want("s1", "f.txt", 9, 10, 11))
}

func TestSourcesThatAreNotInTheClone(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", with(base, "agent one", "agent two", "agent three")...)
	s1 := r.commit("agent work")
	r.note(s1, "s1", "f.txt:6-8")
	squash := r.squash("feature")
	r.write("g.txt", "by hand, after the merge")
	after := r.commit("hand work on main")
	// The host keeps the merge request's head under a ref of its own and
	// deletes the branch.
	r.git("update-ref", "refs/merge-requests/1/head", "feature")
	r.git("branch", "-q", "-D", "feature")

	// A clone made afterwards has main and the notes, not the branch.
	clone := &testRepo{t: t, dir: filepath.Join(filepath.Dir(r.dir), "clone")}
	r.git("clone", "-q", "file://"+r.dir, clone.dir)
	clone.git("fetch", "-q", "origin", "+"+paths.NotesRef+":"+paths.NotesRef)
	if len(Missing(clone.dir, []string{s1})) != 1 {
		t.Fatal("test setup: the clone has the branch commit")
	}
	ix := LoadIndex(clone.dir)
	if n := ix.Note(s1); n == nil || len(n.Files["f.txt"]) != 1 {
		t.Fatalf("the note of a commit the clone does not have is not readable: %+v", n)
	}
	if got := clone.derived([]string{squash}); len(got) != 0 {
		t.Errorf("derived %v without the commits it would be derived from", got)
	}

	// Once the commit is fetched by name, the note can be derived.
	clone.git("fetch", "-q", "--no-tags", "origin", s1)
	got := clone.derived([]string{squash})
	clone.expect("squash commit, sources fetched", got[squash], want("s1", "f.txt", 6, 7, 8))

	// A shallow clone's history stops at a commit that then seems to add
	// every line. Nothing is derived for it, whatever it seems to hold.
	shallow := &testRepo{t: t, dir: filepath.Join(filepath.Dir(r.dir), "shallow")}
	r.git("clone", "-q", "--depth=1", "file://"+r.dir, shallow.dir)
	shallow.git("fetch", "-q", "origin", "+"+paths.NotesRef+":"+paths.NotesRef)
	shallow.git("fetch", "-q", "--no-tags", "origin", s1)
	if !ShallowBoundary(shallow.dir)[after] {
		t.Fatal("test setup: HEAD of the shallow clone is not its boundary")
	}
	if got := shallow.derived([]string{after}); len(got) != 0 {
		t.Errorf("derived %v for the commit a shallow history stops at", got)
	}
}

func TestOneFileGivesTheSameAnswerAsTheWholeCommit(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.write("g.txt", "g one", "g two")
	r.commit("init")
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", with(base, "agent one", "agent two")...)
	r.write("g.txt", "g one", "agent in g", "g two")
	r.write("dir/new file.txt", "agent a", "agent b", "by hand")
	s1 := r.commit("agent work")
	// One of the files has a space in its name.
	r.noteRaw(s1, `{"v":2,"commit":"`+s1+`","files":{"f.txt":[{"lines":"6-7","agent":"claude-code","session":"s1","ts":"t"}],"g.txt":[{"lines":"2","agent":"claude-code","session":"s1","ts":"t"}],"dir/new file.txt":[{"lines":"1-2","agent":"claude-code","session":"s1","ts":"t"}]}}`)
	squash := r.squash("feature")

	whole := Derive(r.dir, LoadIndex(r.dir), []string{squash})[squash]
	if whole == nil {
		t.Fatal("no note derived")
	}
	r.expect("whole commit", flatten(whole), join(want("s1", "f.txt", 6, 7), want("s1", "g.txt", 2), want("s1", "dir/new file.txt", 1, 2)))
	for file := range whole.Files {
		one := Derive(r.dir, LoadIndex(r.dir), []string{squash}, file)[squash]
		if one == nil || !reflect.DeepEqual(one.Files[file], whole.Files[file]) || len(one.Files) != 1 {
			t.Errorf("%s alone: %+v, in the whole commit: %+v", file, one, whole.Files[file])
		}
	}
	// A file no note names costs nothing and yields nothing.
	if got := Derive(r.dir, LoadIndex(r.dir), []string{squash}, "README.md"); len(got) != 0 {
		t.Errorf("derived %v for a file no note names", got)
	}
}

func TestAttributeABranchAgainstItsMergeBase(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", "alpha one", "agent one", "agent two", "beta two", "gamma three", "delta four", "epsilon five")
	s1 := r.commit("agent, first")
	r.note(s1, "s1", "f.txt:2-3")
	r.write("f.txt", "alpha one", "agent one", "TWO, by hand", "beta two", "gamma three", "delta four", "epsilon five", "agent three")
	s2 := r.commit("mixed")
	r.note(s2, "s2", "f.txt:8")
	r.git("checkout", "-q", "main")
	r.write("other.txt", "main moved on")
	r.commit("main moves")

	// What the branch adds over where it left main, before anything is
	// merged: the branch tip is its own anchor.
	mergeBase := r.git("merge-base", "main", "feature")
	n := Attribute(r.dir, LoadIndex(r.dir), s2, mergeBase, s2, []string{s2})
	if n == nil {
		t.Fatal("nothing attributed")
	}
	r.expect("net change of the branch", flatten(n), join(want("s1", "f.txt", 2), want("s2", "f.txt", 8)))
}

func (r *testRepo) noteRaw(sha, body string) {
	r.t.Helper()
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "add", "-f", "-F", "-", sha)
	cmd.Dir = r.dir
	cmd.Stdin = strings.NewReader(body)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git notes add: %v: %s", err, out)
	}
}

func sorted(shas ...string) []string {
	sort.Strings(shas)
	return shas
}

func TestParseAddsCountsHunkLines(t *testing.T) {
	// An added line that reads "++ b/x" prints as "+++ b/x", and a removed
	// "-- a/x" as "--- a/x". Neither is a file header.
	out := "\x00aaaa 100 bbbb\n\n" +
		"diff --git a/f.txt b/f.txt\nindex 1..2 100644\n--- a/f.txt\n+++ b/f.txt\n" +
		"@@ -2 +2,2 @@\n--- a/x\n+++ b/x\n+second\n" +
		"@@ -9,0 +11 @@ context\n+third\n" +
		"diff --git a/sp ace.txt b/sp ace.txt\nnew file mode 100644\n--- /dev/null\n+++ b/sp ace.txt\t\n@@ -0,0 +1 @@\n+only\n"
	adds := parseAdds([]byte(out))
	c := adds["aaaa"]
	if c == nil || c.at != 100 || !reflect.DeepEqual(c.parents, []string{"bbbb"}) {
		t.Fatalf("commit header: %+v", c)
	}
	var numbers []int
	for _, l := range c.files["f.txt"] {
		numbers = append(numbers, l.number)
	}
	if !reflect.DeepEqual(numbers, []int{2, 3, 11}) {
		t.Errorf("f.txt added lines %v, want 2, 3 and 11", numbers)
	}
	if len(c.files["sp ace.txt"]) != 1 || len(c.files) != 2 {
		t.Errorf("files %v", c.files)
	}
}

// A commit made on top of the one being derived, or well after it, is not
// what that one was made from, however alike the two are: an agent that
// writes again, later, what somebody wrote by hand does not make the earlier
// lines its own.
func TestACommitMadeLaterIsNotAnOriginal(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", "package f")
	r.commit("init")
	r.git("branch", "stale")

	withFunction := []string{"package f", "", "func byHand() {", "\tx := compute()", "\ty := x * 2", "\tlog.Print(y)", "\treturn nil", "}"}
	r.write("f.txt", withFunction...)
	byHand := r.commit("written by hand")

	// On top of it: the function is taken out, and an agent puts the same
	// lines back.
	r.git("checkout", "-q", "-b", "rework")
	r.write("f.txt", "package f")
	r.commit("take it out")
	r.write("f.txt", withFunction...)
	again := r.commit("an agent writes it again")
	r.note(again, "s-again", "f.txt:3-8")
	if got := r.derived([]string{byHand}); len(got) != 0 {
		t.Fatalf("a commit took the attribution of a commit made on top of it: %v", got)
	}

	// On a branch cut before it, days later: an agent writes the same
	// function.
	r.git("checkout", "-q", "stale")
	r.write("f.txt", withFunction...)
	r.git("add", "-A")
	r.gitAt(time.Now().Add(72*time.Hour), "commit", "-q", "-m", "an agent writes the same, days later")
	later := r.git("rev-parse", "HEAD")
	r.note(later, "s-later", "f.txt:3-8")

	if got := r.derived([]string{byHand}); len(got) != 0 {
		t.Fatalf("a commit took the attribution of a commit made days after it: %v", got)
	}
}

// The clocks of the machine that made the original and of the host that
// picked it are not the same clock. An original that is a few minutes
// "newer" than its copy is still its original.
func TestAnOriginalWithAClockAFewMinutesAhead(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", "package f")
	r.commit("init")
	r.git("checkout", "-q", "-b", "develop")
	r.write("f.txt", "package f", "", "func agent() {", "\tx := compute()", "\tlog.Print(x)", "\treturn nil", "}")
	r.git("add", "-A")
	now := time.Now()
	r.gitAt(now.Add(5*time.Minute), "commit", "-q", "-m", "agent work")
	original := r.git("rev-parse", "HEAD")
	r.note(original, "s-1", "f.txt:3-7")

	r.git("checkout", "-q", "main")
	r.gitAt(now, "-c", "user.name=Host", "-c", "user.email=host@example.com", "cherry-pick", original)
	picked := r.git("rev-parse", "HEAD")

	r.expect("the pick", r.derived([]string{picked})[picked], want("s-1", "f.txt", 3, 4, 5, 6, 7))
}

// lowerSourceBudget makes maxSources small for one test, so that a handful
// of commits is more than it holds.
func lowerSourceBudget(t *testing.T, n int) {
	t.Helper()
	before := maxSources
	maxSources = n
	t.Cleanup(func() { maxSources = before })
}

// commitAt commits everything with the clock set and returns the commit.
func (r *testRepo) commitAt(at time.Time, message string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.gitAt(at, "commit", "-q", "-m", message)
	return r.git("rev-parse", "HEAD")
}

// The budget is counted per file. A squash that keeps an agent's edit to a
// file few commits touch and edits to a file many touch (a lockfile) is
// credited for both: what CI writes for the whole commit is what blame works
// out for each file alone, and once the note is written blame reads it and
// derives nothing more.
func TestABusyFileTakesNothingFromAnotherFile(t *testing.T) {
	lowerSourceBudget(t, 3)
	r := newRepo(t)
	r.write("quiet.txt", base...)
	r.write("busy.lock", "entry zero")
	r.commit("init")

	start := time.Now().Add(-48 * time.Hour)
	r.git("checkout", "-q", "-b", "feature")
	r.write("quiet.txt", with(base, "quiet agent one", "quiet agent two")...)
	quiet := r.commitAt(start, "agent edits the quiet file")
	r.note(quiet, "s-quiet", "quiet.txt:6-7")
	// More commits to the busy file than the budget holds, every one newer
	// than the commit above.
	lock := []string{"entry zero"}
	var wanted []string
	for i := 1; i <= 5; i++ {
		lock = append(lock, fmt.Sprintf("entry %d", i))
		r.write("busy.lock", lock...)
		sha := r.commitAt(start.Add(time.Duration(i)*time.Hour), fmt.Sprintf("agent bumps the lockfile, %d", i))
		session := fmt.Sprintf("s-lock-%d", i)
		r.note(sha, session, fmt.Sprintf("busy.lock:%d", i+1))
		wanted = append(wanted, want(session, "busy.lock", i+1)...)
	}
	squash := r.squash("feature")

	whole := Derive(r.dir, LoadIndex(r.dir), []string{squash})[squash]
	if whole == nil {
		t.Fatal("no note derived")
	}
	r.expect("whole commit", flatten(whole), join(want("s-quiet", "quiet.txt", 6, 7), wanted))
	for _, file := range []string{"quiet.txt", "busy.lock"} {
		one := Derive(r.dir, LoadIndex(r.dir), []string{squash}, file)[squash]
		if one == nil || !reflect.DeepEqual(one.Files[file], whole.Files[file]) {
			t.Errorf("%s alone: %+v, in the whole commit: %+v", file, one, whole.Files[file])
		}
	}
}

// Commits that cannot be what the commit was made from do not count against
// the budget: newer commits with notes for the same file, on other branches,
// that share no line with it.
func TestCommitsThatCannotBeTheOriginalAreNotCounted(t *testing.T) {
	lowerSourceBudget(t, 2)
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	start := time.Now().Add(-48 * time.Hour)
	r.git("checkout", "-q", "-b", "feature")
	r.write("f.txt", with(base, "agent one", "agent two")...)
	original := r.commitAt(start, "agent work")
	r.note(original, "s1", "f.txt:6-7")
	for i := 1; i <= 4; i++ {
		r.git("checkout", "-q", "-b", fmt.Sprintf("other-%d", i), "main")
		r.write("f.txt", with(base, fmt.Sprintf("somebody else's %d", i), fmt.Sprintf("and their next %d", i))...)
		sha := r.commitAt(start.Add(time.Duration(i)*time.Hour), fmt.Sprintf("unrelated agent work, %d", i))
		r.note(sha, fmt.Sprintf("s-other-%d", i), "f.txt:6-7")
	}
	squash := r.squash("feature")
	r.expect("squash commit", r.derived([]string{squash})[squash], want("s1", "f.txt", 6, 7))
}

// What the budget does bound: of the commits whose change to a file the
// commit keeps, the newest are placed and the rest are not looked at.
func TestTheBudgetKeepsTheNewestCandidates(t *testing.T) {
	r := newRepo(t)
	r.write("f.txt", base...)
	r.commit("init")

	// Two branches that never meet, each with an agent's lines, and a commit
	// that holds both.
	start := time.Now().Add(-48 * time.Hour)
	r.git("checkout", "-q", "-b", "older", "main")
	r.write("f.txt", with(base, "older one", "older two")...)
	older := r.commitAt(start, "agent work, first")
	r.note(older, "s-older", "f.txt:6-7")
	r.git("checkout", "-q", "-b", "newer", "main")
	r.write("f.txt", with([]string{"newer one", "newer two"}, base...)...)
	newer := r.commitAt(start.Add(time.Hour), "agent work, second")
	r.note(newer, "s-newer", "f.txt:1-2")
	r.git("checkout", "-q", "main")
	r.write("f.txt", with([]string{"newer one", "newer two"}, with(base, "older one", "older two")...)...)
	both := r.commit("both, by hand on the host")

	r.expect("within the budget", r.derived([]string{both})[both],
		join(want("s-newer", "f.txt", 1, 2), want("s-older", "f.txt", 8, 9)))
	lowerSourceBudget(t, 1)
	r.expect("one over the budget", r.derived([]string{both})[both], want("s-newer", "f.txt", 1, 2))
}

// A hunk with context in it: two changes that lie close together, joined
// into one hunk. The lines added after the context keep their numbers.
func TestParseAddsCountsContextLines(t *testing.T) {
	out := "\x00aaaa 100 bbbb\n\n" +
		"diff --git a/f.txt b/f.txt\nindex 1..2 100644\n--- a/f.txt\n+++ b/f.txt\n" +
		// The blank line of context has nothing in front of it, as
		// diff.suppressBlankEmpty prints it.
		"@@ -10,2 +10,4 @@ nine\n+ten\n eleven\n\n+thirteen\n" +
		"diff --git a/g.txt b/g.txt\nindex 1..2 100644\n--- a/g.txt\n+++ b/g.txt\n" +
		"@@ -1,2 +1,3 @@\n one\n-two\n+TWO\n+three\n"
	adds := parseAdds([]byte(out))["aaaa"]
	if adds == nil {
		t.Fatal("no commit read")
	}
	numbers := func(file string) []int {
		var out []int
		for _, l := range adds.files[file] {
			out = append(out, l.number)
		}
		return out
	}
	if got := numbers("f.txt"); !reflect.DeepEqual(got, []int{10, 13}) {
		t.Errorf("f.txt added lines %v, want 10 and 13", got)
	}
	if got := numbers("g.txt"); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Errorf("g.txt added lines %v, want 2 and 3", got)
	}
}

// What is derived does not depend on how the machine has git set up to
// print diffs and file names.
func TestGitSettingsDoNotChangeWhatIsDerived(t *testing.T) {
	r := newRepo(t)
	lines := []string{"l1", "l2", "l3", "l4", "l5", "l6", "l7", "l8", "l9", "l10", "", "l12", "l13", "l14"}
	r.write("f.txt", lines...)
	r.commit("init")

	// The agent adds two lines with two lines between them, one of them
	// blank: close enough for diff.interHunkContext to print them as one hunk.
	r.git("checkout", "-q", "-b", "feature")
	edited := with(lines[:9], "agent ten")
	edited = append(edited, "l10", "", "agent thirteen")
	edited = append(edited, lines[11:]...)
	r.write("f.txt", edited...)
	s1 := r.commit("agent work")
	r.note(s1, "s1", "f.txt:10,13")
	// And the file is renamed, with one more line.
	r.git("mv", "f.txt", "g.txt")
	r.write("g.txt", with(edited, "by hand, after the rename")...)
	renamed := r.commit("rename")
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--squash", s1)
	r.git("-c", "user.name=Host", "-c", "user.email=host@example.com", "commit", "-q", "-m", "squash")
	squash := r.git("rev-parse", "HEAD")

	wanted := want("s1", "f.txt", 10, 13)
	r.expect("git as it comes", r.derived([]string{squash})[squash], wanted)
	plain := readAdds(r.dir, []string{renamed}, []string{"g.txt"})[renamed]

	for name, settings := range map[string][]string{
		"no prefix on file names":      {"diff.noprefix=true"},
		"other prefixes on file names": {"diff.srcPrefix=before/", "diff.dstPrefix=after/"},
		"mnemonic prefixes":            {"diff.mnemonicPrefix=true"},
		"hunks joined":                 {"diff.interHunkContext=3"},
		"hunks joined, no prefix":      {"diff.noprefix=true", "diff.interHunkContext=3"},
		"hunks joined, blank context":  {"diff.interHunkContext=3", "diff.suppressBlankEmpty=true"},
		"log follows renames":          {"log.follow=true"},
		"file names quoted in full":    {"core.quotePath=true"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, setting := range settings {
				key, value, _ := strings.Cut(setting, "=")
				r.git("config", key, value)
				t.Cleanup(func() { r.git("config", "--unset", key) })
			}
			sub := &testRepo{t: t, dir: r.dir}
			sub.expect("squash commit", sub.derived([]string{squash})[squash], wanted)
			sub.expect("squash commit, one file", sub.derived([]string{squash}, "f.txt")[squash], wanted)
			if got := readAdds(r.dir, []string{renamed}, []string{"g.txt"})[renamed]; !reflect.DeepEqual(got, plain) {
				t.Errorf("one path of the commit that renames the file reads %+v, and %+v with git as it comes", got, plain)
			}
		})
	}
}

// git prints a file name in quotes, with its bytes escaped, when it holds
// something git escapes: by default every character that is not ASCII. The
// note names the file as it is.
func TestAFileWhoseNameGitQuotes(t *testing.T) {
	names := []string{"café.txt", "dir/naïve file.txt"}
	if runtime.GOOS != "windows" {
		// Not a name Windows allows.
		names = append(names, `say"hi".txt`)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t)
			r.write(name, base...)
			r.commit("init")
			r.git("checkout", "-q", "-b", "feature")
			r.write(name, with(base, "agent one", "agent two")...)
			s1 := r.commit("agent work")
			body, err := json.Marshal(Note{V: 2, Commit: s1, Files: map[string][]Entry{
				name: {{Lines: "6-7", Agent: "claude-code", Session: "s1", TS: "2026-11-27T10:00:00Z"}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			r.noteRaw(s1, string(body))
			r.git("checkout", "-q", "main")
			r.write("other.txt", "main moved on")
			r.commit("main moves")

			squash := r.squash("feature")
			r.expect("squash commit", r.derived([]string{squash})[squash], want("s1", name, 6, 7))
			r.expect("squash commit, one file", r.derived([]string{squash}, name)[squash], want("s1", name, 6, 7))
		})
	}
}

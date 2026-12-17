package ingest

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/spool"
	"github.com/bilanc/posthook/internal/wslpath"
)

var ubuntu = wslpath.Env{Distro: "Ubuntu"}

func TestTranslateWindowsPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
		want    map[string]any
		changed bool
	}{
		{
			name: "an edit in a project opened through wsl.localhost",
			payload: map[string]any{
				"cwd":        `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name":  "Edit",
				"tool_input": map[string]any{"file_path": `\\wsl.localhost\Ubuntu\home\me\app\src\Model\Helper.php`, "old_string": `a\b`, "new_string": `C:\not\a\path`},
			},
			want: map[string]any{
				"cwd":         "/home/me/app",
				"windows_cwd": `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name":   "Edit",
				// Only the path moves: the edit's own text is code, whatever it looks like.
				"tool_input": map[string]any{"file_path": "/home/me/app/src/Model/Helper.php", "old_string": `a\b`, "new_string": `C:\not\a\path`},
			},
			changed: true,
		},
		{
			name: "forward slashes and wsl$, as JetBrains writes them",
			payload: map[string]any{
				"cwd":        "//wsl$/Ubuntu/home/me/app",
				"tool_name":  "Write",
				"tool_input": map[string]any{"file_path": "//wsl$/Ubuntu/home/me/app/a.txt", "content": "x"},
			},
			want: map[string]any{
				"cwd":         "/home/me/app",
				"windows_cwd": "//wsl$/Ubuntu/home/me/app",
				"tool_name":   "Write",
				"tool_input":  map[string]any{"file_path": "/home/me/app/a.txt", "content": "x"},
			},
			changed: true,
		},
		{
			name: "a relative path keeps its place under the translated cwd",
			payload: map[string]any{
				"cwd":        `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name":  "Edit",
				"tool_input": map[string]any{"file_path": `src\Model\Helper.php`, "old_string": "a", "new_string": "b"},
			},
			want: map[string]any{
				"cwd":         "/home/me/app",
				"windows_cwd": `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name":   "Edit",
				"tool_input":  map[string]any{"file_path": "src/Model/Helper.php", "old_string": "a", "new_string": "b"},
			},
			changed: true,
		},
		{
			name: "a transcript on the Windows drive, workspace roots and the agent's own path fields",
			payload: map[string]any{
				"cwd":             `\\wsl.localhost\Ubuntu\home\me\app`,
				"transcript_path": `C:\Users\me\AppData\Local\github-copilot\s1.jsonl`,
				"workspace_roots": []any{`\\wsl.localhost\Ubuntu\home\me\app`, `\\wsl.localhost\Ubuntu\home\me\lib`},
				"tool_name":       "read_file",
				"tool_input":      map[string]any{"filePath": `\\wsl.localhost\Ubuntu\home\me\app\a.php`, "file_path": `\\wsl.localhost\Ubuntu\home\me\app\a.php`},
			},
			want: map[string]any{
				"cwd":             "/home/me/app",
				"windows_cwd":     `\\wsl.localhost\Ubuntu\home\me\app`,
				"transcript_path": "/mnt/c/Users/me/AppData/Local/github-copilot/s1.jsonl",
				"workspace_roots": []any{"/home/me/app", "/home/me/lib"},
				"tool_name":       "read_file",
				"tool_input":      map[string]any{"filePath": "/home/me/app/a.php", "file_path": "/home/me/app/a.php"},
			},
			changed: true,
		},
		{
			name: "a patch: its file lines move, its body does not",
			payload: map[string]any{
				"cwd":       `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name": "apply_patch",
				"tool_input": map[string]any{"command": "*** Begin Patch\r\n" +
					"*** Update File: \\\\wsl.localhost\\Ubuntu\\home\\me\\app\\a.php\r\n" +
					"@@\n-$p = 'C:\\old';\n+$p = '\\\\wsl.localhost\\Ubuntu\\new';\n" +
					"*** Add File: docs\\b.md\n+hello\n" +
					"*** Update File: c.php\n*** Move to: lib\\c.php\n" +
					"*** End Patch\n"},
			},
			want: map[string]any{
				"cwd":         "/home/me/app",
				"windows_cwd": `\\wsl.localhost\Ubuntu\home\me\app`,
				"tool_name":   "apply_patch",
				"tool_input": map[string]any{"command": "*** Begin Patch\r\n" +
					"*** Update File: /home/me/app/a.php\r\n" +
					"@@\n-$p = 'C:\\old';\n+$p = '\\\\wsl.localhost\\Ubuntu\\new';\n" +
					"*** Add File: docs/b.md\n+hello\n" +
					"*** Update File: c.php\n*** Move to: lib/c.php\n" +
					"*** End Patch\n"},
			},
			changed: true,
		},
		{
			name: "another distribution's project is not ours to map",
			payload: map[string]any{
				"cwd":        `\\wsl.localhost\Debian\home\me\app`,
				"tool_name":  "Edit",
				"tool_input": map[string]any{"file_path": `\\wsl.localhost\Debian\home\me\app\a.php`, "old_string": "a", "new_string": "b"},
			},
			want: map[string]any{
				"cwd":        `\\wsl.localhost\Debian\home\me\app`,
				"tool_name":  "Edit",
				"tool_input": map[string]any{"file_path": `\\wsl.localhost\Debian\home\me\app\a.php`, "old_string": "a", "new_string": "b"},
			},
			changed: false,
		},
		{
			name: "an agent inside the distribution is left exactly as it was",
			payload: map[string]any{
				"cwd":       "/home/me/app",
				"tool_name": "Edit",
				// On Linux a backslash is an ordinary character of a file name.
				"tool_input": map[string]any{"file_path": `notes\draft.md`, "old_string": "a", "new_string": "b"},
			},
			want: map[string]any{
				"cwd":        "/home/me/app",
				"tool_name":  "Edit",
				"tool_input": map[string]any{"file_path": `notes\draft.md`, "old_string": "a", "new_string": "b"},
			},
			changed: false,
		},
		{
			name:    "an event with no paths",
			payload: map[string]any{"prompt": `fix C:\thing`, "session_id": "s"},
			want:    map[string]any{"prompt": `fix C:\thing`, "session_id": "s"},
			changed: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := translateWindowsPaths(tc.payload, ubuntu)
			if changed != tc.changed {
				t.Errorf("changed = %v, want %v", changed, tc.changed)
			}
			if !reflect.DeepEqual(tc.payload, tc.want) {
				got, _ := json.MarshalIndent(tc.payload, "", "  ")
				want, _ := json.MarshalIndent(tc.want, "", "  ")
				t.Errorf("payload =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// insideWSLOnly skips a test that plays an event arriving inside a WSL
// distribution: it writes a native path as a \\wsl.localhost one, which only
// reads back on a system with Linux paths.
func insideWSLOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("plays an event inside WSL; nothing to check on Windows itself")
	}
}

// asWindowsSees writes a path inside the distribution the way an editor on
// Windows names it.
func asWindowsSees(distro, linuxPath string) string {
	return `\\wsl.localhost\` + distro + strings.ReplaceAll(linuxPath, "/", `\`)
}

func deliverFromWSL(t *testing.T, distro, hookCwd string, payload map[string]any) {
	t.Helper()
	deliverFromWSLAt(t, distro, hookCwd, time.Now(), payload)
}

func deliverFromWSLAt(t *testing.T, distro, hookCwd string, at time.Time, payload map[string]any) {
	t.Helper()
	deliverFromWSLVia(t, "", distro, hookCwd, at, payload)
}

// deliverFromWSLVia delivers through one of the two hook files: "" is the
// Windows user's, "repo" the repository's.
func deliverFromWSLVia(t *testing.T, via, distro, hookCwd string, at time.Time, payload map[string]any) {
	t.Helper()
	if err := ProcessAgentEnvelope(envelopeFromWSL(t, via, distro, hookCwd, at, payload)); err != nil {
		t.Fatalf("ProcessAgentEnvelope: %v", err)
	}
}

func envelopeFromWSL(t *testing.T, via, distro, hookCwd string, at time.Time, payload map[string]any) spool.Envelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return spool.Envelope{
		Agent: copilotAgentSlug, Cwd: hookCwd, ReceivedAt: at.UTC().Format(time.RFC3339Nano),
		Payload: raw, WSLDistro: distro, Via: via,
	}
}

// Copilot in a JetBrains IDE on Windows, editing a project that lives in
// WSL: the hook is forwarded into the distribution (so the envelope names
// it), the payload is the camelCase one JetBrains' event names select, and
// every path in it is a \\wsl.localhost path. The edit must land on the
// repository and file posthook sees commits for.
func TestCopilotFromWindowsIntoWSL(t *testing.T) {
	insideWSLOnly(t)
	home := isolateIngest(t)
	// The repository's real path: macOS reaches its temp directory through a
	// symlink, and the stored path is the resolved one.
	repo, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(repo, "repo-wsl")
	initRepo(t, repo)
	rel := "src/Model/DummyHelper.php"
	target := filepath.Join(repo, rel)
	writeFile(t, target, "<?php\nclass DummyHelper\n{\n    // todo\n}\n")

	deliverFromWSL(t, "Ubuntu", "/mnt/c/Program Files/JetBrains", map[string]any{
		"sessionId": "jb-1",
		"timestamp": 1765800000000,
		"cwd":       asWindowsSees("Ubuntu", repo),
		"prompt":    "add a method",
	})

	// postToolUse fires after the IDE has written the file.
	writeFile(t, target, "<?php\nclass DummyHelper\n{\n    public function one(): int\n    {\n        return 1;\n    }\n}\n")
	deliverFromWSL(t, "Ubuntu", "/mnt/c/Program Files/JetBrains", map[string]any{
		"sessionId": "jb-1",
		"timestamp": 1765800005000,
		"cwd":       asWindowsSees("Ubuntu", repo),
		"toolName":  "replace_string_in_file",
		"toolArgs": map[string]any{
			"filePath":  asWindowsSees("Ubuntu", target),
			"oldString": "    // todo\n",
			"newString": "    public function one(): int\n    {\n        return 1;\n    }\n",
		},
		"toolResult": map[string]any{"resultType": "success", "textResultForLlm": "ok"},
	})

	db := openDB(t)
	var cwd, filePath string
	var relFilePath, repoID, storedTool, originalTool, storedPath, windowsCwd sql.NullString
	if err := db.QueryRow(`
		SELECT cwd, file_path, rel_file_path, repo_id,
		       json_extract(payload, '$.tool_name'), json_extract(payload, '$.copilot_tool_name'),
		       json_extract(payload, '$.tool_input.file_path'), json_extract(payload, '$.windows_cwd')
		FROM events WHERE agent_slug = ? AND session_id = ? AND event_type = 'PostToolUse'`, copilotAgentSlug, "jb-1").
		Scan(&cwd, &filePath, &relFilePath, &repoID, &storedTool, &originalTool, &storedPath, &windowsCwd); err != nil {
		t.Fatalf("event row: %v", err)
	}
	if cwd != repo {
		t.Errorf("cwd = %q, want the Linux path %q", cwd, repo)
	}
	if filePath != target || relFilePath.String != rel {
		t.Errorf("file = %q (rel %q), want %q (rel %q)", filePath, relFilePath.String, target, rel)
	}
	if !repoID.Valid {
		t.Error("the event was not tied to the repository")
	}
	if storedTool.String != "Edit" || originalTool.String != "replace_string_in_file" {
		t.Errorf("stored tool = %q (original %q)", storedTool.String, originalTool.String)
	}
	if storedPath.String != target {
		t.Errorf("stored tool_input.file_path = %q, want %q", storedPath.String, target)
	}
	if windowsCwd.String != asWindowsSees("Ubuntu", repo) {
		t.Errorf("windows_cwd = %q, want the path the agent reported", windowsCwd.String)
	}
	if got := rangesForSession(t, db, "jb-1"); len(got) != 1 || got[0] != (rangeRow{4, 7}) {
		t.Errorf("line ranges = %+v, want [{4 7}]", got)
	}

	// The session and the prompt event belong to the same repository.
	var sessionRepo, sessionCwd sql.NullString
	if err := db.QueryRow(`SELECT repo_id, cwd FROM sessions WHERE id = ?`, "jb-1").Scan(&sessionRepo, &sessionCwd); err != nil {
		t.Fatalf("session row: %v", err)
	}
	if sessionRepo.String != repoID.String || sessionCwd.String != repo {
		t.Errorf("session repo = %q cwd = %q, want %q and %q", sessionRepo.String, sessionCwd.String, repoID.String, repo)
	}
	var prompts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND event_type = 'UserPromptSubmit'`, "jb-1").Scan(&prompts); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 {
		t.Errorf("prompt events = %d, want 1", prompts)
	}
}

// The same event forwarded into a different distribution than the one the
// project is in cannot be placed, and must not be guessed at.
func TestCopilotFromWindowsIntoAnotherDistribution(t *testing.T) {
	insideWSLOnly(t)
	home := isolateIngest(t)
	repo, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(repo, "repo-other-distro")
	initRepo(t, repo)
	target := filepath.Join(repo, "a.txt")
	writeFile(t, target, "one\n")

	deliverFromWSL(t, "Debian", "/", map[string]any{
		"sessionId": "jb-other",
		"cwd":       asWindowsSees("Ubuntu", repo),
		"toolName":  "create_file",
		"toolArgs":  map[string]any{"filePath": asWindowsSees("Ubuntu", target), "content": "one\n"},
		"toolResult": map[string]any{
			"resultType": "success",
		},
	})
	db := openDB(t)
	var filePath string
	var repoID sql.NullString
	if err := db.QueryRow(`SELECT file_path, repo_id FROM events WHERE session_id = ? AND event_type = 'PostToolUse'`, "jb-other").Scan(&filePath, &repoID); err != nil {
		t.Fatalf("event row: %v", err)
	}
	if repoID.Valid {
		t.Errorf("an event for another distribution's files was tied to repository %s", repoID.String)
	}
	// A path that cannot be translated is absolute somewhere else. It is
	// stored as the agent wrote it, not joined onto the working directory.
	if want := asWindowsSees("Ubuntu", target); filePath != want {
		t.Errorf("file = %q, want the path as the agent reported it, %q", filePath, want)
	}
}

// The forwarding hook can sit in the Windows user's hook directory and in the
// repository at once. An editor that reads both runs both for one tool call:
// the edit must be stored once, and two different edits must both be kept.
func TestCopilotFromWindowsDeliveredTwiceIsStoredOnce(t *testing.T) {
	insideWSLOnly(t)
	home := isolateIngest(t)
	repo, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(repo, "repo-twice")
	initRepo(t, repo)
	target := filepath.Join(repo, "a.txt")
	writeFile(t, target, "one\ntwo\n")

	edit := func(session string, timestamp int64, added string) map[string]any {
		return map[string]any{
			"sessionId": session,
			"timestamp": timestamp,
			"cwd":       asWindowsSees("Ubuntu", repo),
			"toolName":  "replace_string_in_file",
			"toolArgs":  map[string]any{"filePath": asWindowsSees("Ubuntu", target), "oldString": "one\n", "newString": "one\n" + added + "\n"},
			"toolResult": map[string]any{
				"resultType": "success",
			},
		}
	}
	count := func(session string) int {
		t.Helper()
		var n int
		if err := openDB(t).QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND event_type = 'PostToolUse'`, session).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := time.Now()

	// One tool call, two hook files: the same event, a moment apart, whether
	// or not the editor stamped each delivery with its own time.
	deliverFromWSLVia(t, "", "Ubuntu", "/", start, edit("jb-twice", 1765800005000, "1.5"))
	deliverFromWSLVia(t, "repo", "Ubuntu", "/", start.Add(300*time.Millisecond), edit("jb-twice", 1765800005000, "1.5"))
	deliverFromWSLVia(t, "repo", "Ubuntu", "/", start.Add(600*time.Millisecond), edit("jb-twice", 1765800005300, "1.5"))
	if n := count("jb-twice"); n != 1 {
		t.Errorf("one tool call delivered three times stored %d events, want 1", n)
	}

	// Two calls that look alike, each through both files. An editor that
	// sends no call id gives nothing else to tell them apart by, and both
	// are events: only the other file's delivery of each is dropped.
	for i, via := range []string{"", "repo", "", "repo"} {
		at := start.Add(time.Duration(i) * 300 * time.Millisecond)
		deliverFromWSLVia(t, via, "Ubuntu", "/", at, edit("jb-alike", 1765800005000+int64(i), "1.6"))
	}
	if n := count("jb-alike"); n != 2 {
		t.Errorf("two like calls through two hook files stored %d events, want 2", n)
	}
	// With one hook file there is no second delivery at all, so nothing is
	// ever dropped.
	for i := 0; i < 2; i++ {
		at := start.Add(time.Duration(i) * 300 * time.Millisecond)
		deliverFromWSLVia(t, "repo", "Ubuntu", "/", at, edit("jb-one-file", 1765800005000+int64(i), "1.6"))
	}
	if n := count("jb-one-file"); n != 2 {
		t.Errorf("two like calls through one hook file stored %d events, want 2", n)
	}

	// A different edit right after it is its own event.
	deliverFromWSLAt(t, "Ubuntu", "/", start.Add(900*time.Millisecond), edit("jb-twice", 1765800005900, "1.7"))
	if n := count("jb-twice"); n != 2 {
		t.Errorf("after a different edit: %d events, want 2", n)
	}

	// The same call made again later is a new event, not a repeat.
	deliverFromWSLAt(t, "Ubuntu", "/", start.Add(time.Minute), edit("jb-twice", 1765800065000, "1.5"))
	if n := count("jb-twice"); n != 3 {
		t.Errorf("after the same edit a minute on: %d events, want 3", n)
	}

	// An agent inside the distribution is never deduplicated: it has one
	// hook file, and its payload has no Windows path to mark it forwarded.
	linux := map[string]any{
		"sessionId": "cli-twice", "cwd": repo, "toolName": "replace_string_in_file",
		"toolArgs":   map[string]any{"filePath": target, "oldString": "one\n", "newString": "one\n1.5\n"},
		"toolResult": map[string]any{"resultType": "success"},
	}
	deliverFromWSLAt(t, "Ubuntu", repo, start, linux)
	deliverFromWSLAt(t, "Ubuntu", repo, start.Add(300*time.Millisecond), linux)
	if n := count("cli-twice"); n != 2 {
		t.Errorf("events from inside the distribution: %d, want both kept", n)
	}
}

// A write that fails leaves the envelope in the spool, and the worker hands it
// over again. It has to be stored then: taking it for a repeat of itself
// would lose the edit.
func TestCopilotFromWindowsIsStoredWhenTheWriteIsRetried(t *testing.T) {
	insideWSLOnly(t)
	home := isolateIngest(t)
	repo, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(repo, "repo-retry")
	initRepo(t, repo)
	target := filepath.Join(repo, "a.txt")
	writeFile(t, target, "one\ntwo\n")
	db := openDB(t)
	count := func(session string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND event_type = 'PostToolUse'`, session).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := time.Now()

	for _, order := range []struct {
		session string
		// otherFirst has the other hook file's delivery arrive before the
		// retry, not after it.
		otherFirst bool
	}{{"jb-retry", false}, {"jb-retry-other-first", true}} {
		payload := map[string]any{
			"sessionId": order.session,
			"timestamp": 1765800005000,
			"cwd":       asWindowsSees("Ubuntu", repo),
			"toolName":  "replace_string_in_file",
			"toolArgs":  map[string]any{"filePath": asWindowsSees("Ubuntu", target), "oldString": "one\n", "newString": "one\n1.5\n"},
			"toolResult": map[string]any{
				"resultType": "success",
			},
		}
		first := envelopeFromWSL(t, "", "Ubuntu", "/", start, payload)
		other := envelopeFromWSL(t, "repo", "Ubuntu", "/", start.Add(300*time.Millisecond), payload)

		if _, err := db.Exec(`CREATE TRIGGER refuse_events BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'refused for the test'); END`); err != nil {
			t.Fatal(err)
		}
		if err := ProcessAgentEnvelope(first); err == nil {
			t.Fatal("the write was meant to fail")
		}
		if _, err := db.Exec(`DROP TRIGGER refuse_events`); err != nil {
			t.Fatal(err)
		}
		if n := count(order.session); n != 0 {
			t.Fatalf("%s: %d events after a refused write, want none", order.session, n)
		}

		rest := []spool.Envelope{first, other}
		if order.otherFirst {
			rest = []spool.Envelope{other, first}
		}
		for i, env := range rest {
			if err := ProcessAgentEnvelope(env); err != nil {
				t.Fatalf("%s: %v", order.session, err)
			}
			// Whichever of the two comes first is stored: a delivery whose
			// write failed is not one the other can be a repeat of.
			if n := count(order.session); n != 1 {
				t.Errorf("%s: %d events after delivery %d of 2, want 1", order.session, n, i+1)
			}
		}
	}
}

func TestAnswerSelfTest(t *testing.T) {
	isolateIngest(t)
	payload := []byte(`{"posthook_selftest":"selftest-4c1d-9a2e","sessionId":"posthook-selftest","note":"naïve ✓"}`)
	env := spool.Envelope{Agent: copilotAgentSlug, Cwd: "/home/me/app", WSLDistro: "Ubuntu", ReceivedAt: "now", Payload: payload}
	if !answerSelfTest(env) {
		t.Fatal("a self-test payload should be answered, not spooled")
	}
	data, err := os.ReadFile(SelfTestReportPath("selftest-4c1d-9a2e"))
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	var report SelfTestReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if string(report.Payload) != string(payload) {
		t.Errorf("report payload = %s, want the bytes received", report.Payload)
	}
	if report.Cwd != "/home/me/app" || report.WSLDistro != "Ubuntu" || report.Agent != copilotAgentSlug {
		t.Errorf("report = %+v", report)
	}

	for name, raw := range map[string]string{
		"an ordinary event":                  `{"sessionId":"s","toolName":"edit"}`,
		"the key inside an edit's text":      `{"sessionId":"s","toolArgs":{"content":"\"posthook_selftest\""}}`,
		"a name that would leave the folder": `{"posthook_selftest":"../../../etc/x"}`,
		"a name that is too short":           `{"posthook_selftest":"abc"}`,
		"not JSON":                           `"posthook_selftest" oops`,
	} {
		if answerSelfTest(spool.Envelope{Agent: copilotAgentSlug, Payload: []byte(raw)}) {
			t.Errorf("%s was taken for a self-test", name)
		}
	}
	entries, _ := os.ReadDir(SelfTestDir())
	if len(entries) != 1 {
		t.Errorf("self-test folder holds %d files, want only the one report", len(entries))
	}
}

func TestCaptureHookOnlyWhenSwitchedOn(t *testing.T) {
	isolateIngest(t)
	env := spool.Envelope{Agent: copilotAgentSlug, Cwd: "/home/me/app", WSLDistro: "Ubuntu", ReceivedAt: "t1", Payload: []byte(`{"toolName":"edit"}`)}

	captureHook(env)
	if _, err := os.Stat(HookCapturePath()); !os.IsNotExist(err) {
		t.Fatalf("capture wrote without being switched on: %v", err)
	}

	writeFile(t, HookCaptureSwitchPath(), "")
	captureHook(env)
	env.ReceivedAt, env.Payload = "t2", []byte("not json at all")
	captureHook(env)

	data, err := os.ReadFile(HookCapturePath())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("captured %d lines, want 2:\n%s", len(lines), data)
	}
	var first struct {
		ReceivedAt string `json:"received_at"`
		Agent      string `json:"agent"`
		Cwd        string `json:"cwd"`
		WSLDistro  string `json:"wsl_distro"`
		Payload    string `json:"payload"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first.Payload != `{"toolName":"edit"}` || first.Agent != copilotAgentSlug || first.WSLDistro != "Ubuntu" || first.Cwd != "/home/me/app" || first.ReceivedAt != "t1" {
		t.Errorf("first capture = %+v", first)
	}
	if !strings.Contains(lines[1], "not json at all") {
		t.Errorf("a payload that is not JSON should be kept as text: %s", lines[1])
	}
}

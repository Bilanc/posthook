package installers

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/bilanc/posthook/internal/paths"
)

// These tests touch no files and no HOME, so CI runs them on Windows too
// (.github/workflows/test.yml selects them by name).

func TestPosthookCommandLeavesPlainPathsAlone(t *testing.T) {
	// Exactly what every earlier release wrote, so existing configs are not
	// rewritten on upgrade.
	for _, bin := range []string{"/Users/sam/.local/bin/posthook", "/opt/homebrew/bin/posthook", "/home/dev/go/bin/posthook"} {
		if got, want := hookCommand(bin, "claude-code", "darwin"), bin+" ingest --agent claude-code"; got != want {
			t.Errorf("hookCommand(%q) = %q, want %q", bin, got, want)
		}
	}
}

func TestPosthookCommandQuotesPathsShellsWouldSplit(t *testing.T) {
	cases := []struct{ bin, want string }{
		{"/Users/sam/Desktop - MacBook Pro (7)/posthook", `"/Users/sam/Desktop - MacBook Pro (7)/posthook" ingest --agent cursor`},
		{`/tmp/a$b/posthook`, `"/tmp/a\$b/posthook" ingest --agent cursor`},
		{"/tmp/a`b\"c\\d/posthook", "\"/tmp/a\\`b\\\"c\\\\d/posthook\" ingest --agent cursor"},
	}
	for _, c := range cases {
		if got := hookCommand(c.bin, "cursor", "linux"); got != c.want {
			t.Errorf("hookCommand(%q) = %q, want %q", c.bin, got, c.want)
		}
	}
}

func TestPosthookCommandOnWindows(t *testing.T) {
	cases := []struct{ bin, want string }{
		{`C:\Users\jane\AppData\Local\posthook\posthook.exe`, `C:/Users/jane/AppData/Local/posthook/posthook.exe ingest --agent codex`},
		{`C:\Users\Jane Doe\AppData\Local\posthook\posthook.exe`, `"C:/Users/Jane Doe/AppData/Local/posthook/posthook.exe" ingest --agent codex`},
		{`C:\Program Files (x86)\posthook\posthook.exe`, `"C:/Program Files (x86)/posthook/posthook.exe" ingest --agent codex`},
	}
	for _, c := range cases {
		if got := hookCommand(c.bin, "codex", "windows"); got != c.want {
			t.Errorf("hookCommand(%q) = %q, want %q", c.bin, got, c.want)
		}
	}
}

// TestPosthookCommandPathSurvivesSh hands each quoted path to a real sh and
// checks that it comes back as one unchanged word.
func TestPosthookCommandPathSurvivesSh(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	for _, p := range []string{
		"/plain/posthook",
		"/Users/sam/Desktop - MacBook Pro (7)/posthook",
		"/tmp/it's here/posthook",
		"/tmp/$HOME and `id` and \"quotes\" and \\back/posthook",
		"/tmp/a;b&c|d*e?f!g~h#i/posthook",
	} {
		out, err := exec.Command(sh, "-c", "printf '%s' "+shellWord(p, "linux")).Output()
		if err != nil {
			t.Fatalf("sh -c for %q: %v", p, err)
		}
		if string(out) != p {
			t.Errorf("sh read %q back as %q", p, out)
		}
	}
}

func TestPowerShellCommand(t *testing.T) {
	cases := []struct{ bin, want string }{
		{`C:\Users\jane\posthook.exe`, `& 'C:/Users/jane/posthook.exe' ingest --agent github-copilot`},
		{`C:\Users\Jane Doe\posthook.exe`, `& 'C:/Users/Jane Doe/posthook.exe' ingest --agent github-copilot`},
		{`C:\Users\O'Brien\posthook.exe`, `& 'C:/Users/O''Brien/posthook.exe' ingest --agent github-copilot`},
		{"C:\\Users\\Sam\u2019s PC\\posthook.exe", "& 'C:/Users/Sam\u2019\u2019s PC/posthook.exe' ingest --agent github-copilot"},
	}
	for _, c := range cases {
		if got := powerShellCommand(c.bin, "github-copilot", "windows"); got != c.want {
			t.Errorf("powerShellCommand(%q) = %q, want %q", c.bin, got, c.want)
		}
	}
}

// TestPowerShellCommandPathSurvivesPowerShell hands each quoted path to a
// real PowerShell, where there is one, and checks it comes back unchanged.
func TestPowerShellCommandPathSurvivesPowerShell(t *testing.T) {
	ps, err := exec.LookPath("pwsh")
	if err != nil {
		if ps, err = exec.LookPath("powershell"); err != nil {
			t.Skip("no PowerShell on PATH")
		}
	}
	for _, p := range []string{
		"C:/Users/Jane Doe/posthook.exe",
		"C:/Users/O'Brien/$env:USERNAME/(x86)/posthook.exe",
	} {
		out, err := exec.Command(ps, "-NoProfile", "-NonInteractive", "-Command", "[Console]::Out.Write("+powerShellQuote(p)+")").Output()
		if err != nil {
			t.Fatalf("%s for %q: %v", ps, p, err)
		}
		if string(out) != p {
			t.Errorf("PowerShell read %q back as %q", p, out)
		}
	}
}

func TestPosthookCommandForPowerShellAgents(t *testing.T) {
	// Cursor and Codex run hooks in PowerShell on Windows, in sh elsewhere.
	if got, want := powerShellAgentCommandFor(`C:\Users\Jane Doe\posthook.exe`, "cursor", "windows"), `& 'C:/Users/Jane Doe/posthook.exe' ingest --agent cursor`; got != want {
		t.Errorf("windows: got %q, want %q", got, want)
	}
	if got, want := powerShellAgentCommandFor("/opt/bin/posthook", "cursor", "darwin"), "/opt/bin/posthook ingest --agent cursor"; got != want {
		t.Errorf("darwin: got %q, want %q", got, want)
	}
}

func TestPosthookCommandCopilotPowerShellOnlyOnWindows(t *testing.T) {
	mac := copilotHookEntry("/opt/bin/posthook", "darwin")
	if _, ok := mac["powershell"]; ok {
		t.Errorf("entry outside Windows has a powershell line: %v", mac)
	}
	win := copilotHookEntry(`C:\Users\Jane Doe\posthook.exe`, "windows")
	if got, want := win["command"], `"C:/Users/Jane Doe/posthook.exe" ingest --agent github-copilot`; got != want {
		t.Errorf("command = %q, want %q", got, want)
	}
	if got, want := win["powershell"], `& 'C:/Users/Jane Doe/posthook.exe' ingest --agent github-copilot`; got != want {
		t.Errorf("powershell = %q, want %q", got, want)
	}
	if !isPosthookCopilotEntry(win) {
		t.Errorf("the Windows entry is not recognised as posthook's")
	}
}

func TestIsPosthookCommandRecognisesEveryForm(t *testing.T) {
	ours := []string{
		"/old/posthook ingest --agent cursor",
		`"/Users/sam/My Tools/posthook" ingest --agent cursor`,
		`C:/Users/jane/posthook.exe ingest --agent cursor`,
		`C:\Users\jane\posthook.exe ingest --agent cursor`,
		`"C:/Users/Jane Doe/posthook.exe" ingest --agent cursor`,
		`& 'C:/Users/Jane Doe/posthook.exe' ingest --agent cursor`,
		`C:\Tools\POSTHOOK.EXE ingest --agent cursor`,
	}
	for _, cmd := range ours {
		if !IsPosthookCommand(cmd, "cursor") {
			t.Errorf("IsPosthookCommand(%q) = false, want true", cmd)
		}
	}
	notOurs := []string{
		"echo user",
		"/old/posthook ingest --agent claude-code", // another agent's slug
		"/old/posthook-helper ingest --agent cursor",
		"/old/posthook status --agent cursor",
	}
	for _, cmd := range notOurs {
		if IsPosthookCommand(cmd, "cursor") {
			t.Errorf("IsPosthookCommand(%q) = true, want false", cmd)
		}
	}

	// Whatever posthook writes, it must recognise again on the next run,
	// or init would add a second copy and uninstall would leave it behind.
	bins := map[string][]string{
		"darwin":  {"/opt/bin/posthook", "/Users/sam/Desktop - MacBook Pro (7)/posthook"},
		"windows": {`C:\Users\jane\posthook.exe`, `C:\Users\Jane Doe\AppData\Local\posthook\posthook.exe`},
	}
	for goos, list := range bins {
		for _, bin := range list {
			for _, cmd := range []string{hookCommand(bin, "codex", goos), powerShellCommand(bin, "codex", goos)} {
				if !IsPosthookCommand(cmd, "codex") {
					t.Errorf("%s: posthook does not recognise its own command %q", goos, cmd)
				}
				// uninstall decides from the config file's raw text.
				js, _ := json.Marshal(map[string]any{"command": cmd})
				tm, _ := toml.Marshal(map[string]any{"command": cmd})
				for _, text := range []string{string(js), string(tm)} {
					if !paths.MentionsIngestCommand(text) {
						t.Errorf("%s: config text %q not recognised", goos, strings.TrimSpace(text))
					}
				}
			}
		}
	}
}

func TestHookScriptQuotesTheBinaryForSh(t *testing.T) {
	// A plain path gives exactly the hook earlier releases wrote.
	const bin = "/Users/sam/.local/bin/posthook"
	want := "#!/bin/sh\n" + hookMarker + "\n" +
		"# Captures commit metadata after every successful commit. Safe to fail silently.\n" +
		`"` + bin + `" ingest --kind git-commit --repo-root "$(git rev-parse --show-toplevel)" --sha "$(git rev-parse HEAD)" >/dev/null 2>&1 || true` + "\n" +
		`"` + bin + `" notes configure "$(git rev-parse --show-toplevel)" >/dev/null 2>&1 || true` + "\n"
	if got := hookScriptFor(bin, "darwin"); got != want {
		t.Errorf("hookScriptFor(%q) =\n%s\nwant\n%s", bin, got, want)
	}

	win := hookScriptFor(`C:\Users\Jane Doe\posthook.exe`, "windows")
	if !strings.Contains(win, "\n\"C:/Users/Jane Doe/posthook.exe\" ingest --kind git-commit ") ||
		!strings.Contains(win, "\n\"C:/Users/Jane Doe/posthook.exe\" notes configure ") {
		t.Errorf("Windows hook does not run the binary by its quoted forward-slash path:\n%s", win)
	}
	if odd := hookScriptFor("/tmp/a$b/posthook", "linux"); !strings.Contains(odd, `"/tmp/a\$b/posthook" ingest`) {
		t.Errorf("$ in the path is not escaped for sh:\n%s", odd)
	}
}

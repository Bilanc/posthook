package paths

import (
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

const (
	PosthookMarker = "posthook ingest"

	// NotesRef is the Git Notes ref used to carry line attribution data with
	// the repo. The post-commit hook self-configures push/fetch refspecs on
	// remote.origin so attribution travels with the code.
	NotesRef = "refs/notes/posthook"
)

// ingestCommand matches posthook's ingest command however the binary path
// was written: bare or quoted, with or without .exe, and inside a JSON or TOML
// string, where the closing quote is escaped.
var ingestCommand = regexp.MustCompile(`(?i)posthook(?:\.exe)?(?:\\?["'])?\s+ingest\b`)

// MentionsIngestCommand reports whether s holds posthook's ingest command, a
// hook command line or the text of a config file that carries one.
// PosthookMarker alone misses a quoted path and posthook.exe on Windows.
func MentionsIngestCommand(s string) bool {
	return ingestCommand.MatchString(s)
}

// Home is the user's home directory. A hook can be started with next to no
// environment (an editor on Windows forwarding into WSL through wsl.exe -e,
// which runs no login shell), so when HOME is not set the account's own
// record is asked: without it every path below would be relative to wherever
// the hook happened to start.
func Home() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

func PosthookDir() string        { return filepath.Join(Home(), ".posthook") }
func DBPath() string             { return filepath.Join(PosthookDir(), "posthook.db") }
func GitTemplateDir() string     { return filepath.Join(PosthookDir(), "git-template") }
func GitPathFile() string        { return filepath.Join(PosthookDir(), "git-path") }
func ClaudeSettingsPath() string { return filepath.Join(Home(), ".claude", "settings.json") }
func CursorHooksPath() string    { return filepath.Join(Home(), ".cursor", "hooks.json") }
func CodexConfigPath() string    { return filepath.Join(Home(), ".codex", "config.toml") }

// CopilotDir is GitHub Copilot's user directory, shared by Copilot CLI and
// VS Code's Copilot session target. COPILOT_HOME relocates it, and Copilot
// reads hooks from <dir>/hooks/*.json.
func CopilotDir() string {
	if v := os.Getenv("COPILOT_HOME"); v != "" {
		return v
	}
	return filepath.Join(Home(), ".copilot")
}

// CopilotHooksPath is posthook's own hook file. Copilot merges every
// *.json in the hooks directory, so posthook keeps its entries in a file it
// owns instead of editing one the user wrote.
func CopilotHooksPath() string { return filepath.Join(CopilotDir(), "hooks", "posthook.json") }

// CopilotSessionStateDir holds one directory per Copilot CLI session, each
// with an events.jsonl transcript (model, token usage, prompts, tool calls).
func CopilotSessionStateDir() string { return filepath.Join(CopilotDir(), "session-state") }

// PiAgentDir is Pi's (pi.dev) configuration directory. PI_CODING_AGENT_DIR
// relocates it the way Pi itself honours it, "~" included.
func PiAgentDir() string {
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		switch {
		case v == "~":
			return Home()
		case strings.HasPrefix(v, "~/"):
			return filepath.Join(Home(), v[2:])
		}
		return v
	}
	return filepath.Join(Home(), ".pi", "agent")
}

// PiExtensionPath is posthook's own Pi extension. Pi loads every *.ts file in
// <agent dir>/extensions, so posthook owns this one file outright.
func PiExtensionPath() string { return filepath.Join(PiAgentDir(), "extensions", "posthook.ts") }

// VSCodeUserDirs lists the VS Code user-data directories that can exist on
// this platform (stable and Insiders). Copilot Chat writes its per-workspace
// transcripts under <dir>/workspaceStorage/<hash>/GitHub.copilot-chat/ and
// its global state under <dir>/globalStorage/github.copilot-chat/.
func VSCodeUserDirs() []string {
	var bases []string
	switch runtime.GOOS {
	case "darwin":
		bases = []string{filepath.Join(Home(), "Library", "Application Support")}
	case "windows":
		if v := os.Getenv("APPDATA"); v != "" {
			bases = []string{v}
		}
	default:
		if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
			bases = []string{v}
		} else {
			bases = []string{filepath.Join(Home(), ".config")}
		}
	}
	var out []string
	for _, b := range bases {
		for _, product := range []string{"Code", "Code - Insiders"} {
			out = append(out, filepath.Join(b, product, "User"))
		}
	}
	return out
}

// DashDir is where install.sh stages the built Next.js standalone dashboard
// (the contents of dash/.next/standalone) so `posthook dash` can spawn it
// without depending on where the source tree lives.
func DashDir() string { return filepath.Join(PosthookDir(), "dash") }

// DashServer is the standalone Next.js entrypoint inside DashDir.
func DashServer() string { return filepath.Join(DashDir(), "server.js") }

// DashPidFile records the PID of the background dashboard server so repeated
// `posthook dash` invocations reuse the running server instead of spawning
// duplicates.
func DashPidFile() string { return filepath.Join(PosthookDir(), "dash.pid") }

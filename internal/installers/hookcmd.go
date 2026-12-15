package installers

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/bilanc/posthook/internal/paths"
)

// IsPosthookCommand reports whether a hook command is one of ours: posthook's
// ingest command for agentSlug, wherever the binary lives and however its
// path was written (bare or quoted, with or without .exe, or behind
// PowerShell's call operator).
func IsPosthookCommand(cmd, agentSlug string) bool {
	return paths.MentionsIngestCommand(cmd) && strings.Contains(cmd, agentSlug)
}

// PosthookCommandFor is the command an agent's hook runs to hand its event
// to posthook, written for sh, bash, zsh and cmd.exe. On Windows Claude Code
// runs hooks in Git Bash, so this suits it there too. Cursor and Codex run
// them in PowerShell (powerShellAgentCommand), and Copilot entries carry a
// powershell line of their own.
func PosthookCommandFor(binaryPath, agentSlug string) string {
	return hookCommand(binaryPath, agentSlug, runtime.GOOS)
}

func hookCommand(binaryPath, agentSlug, goos string) string {
	return fmt.Sprintf("%s ingest --agent %s", shellWord(binaryPath, goos), agentSlug)
}

// powerShellAgentCommand is the command for an agent that runs its hooks in
// PowerShell on Windows and in sh elsewhere: Cursor and Codex both do.
func powerShellAgentCommand(binaryPath, agentSlug string) string {
	return powerShellAgentCommandFor(binaryPath, agentSlug, runtime.GOOS)
}

func powerShellAgentCommandFor(binaryPath, agentSlug, goos string) string {
	if goos == "windows" {
		return powerShellCommand(binaryPath, agentSlug, goos)
	}
	return hookCommand(binaryPath, agentSlug, goos)
}

// powerShellCommand is the command for PowerShell, which reads a quoted path
// at the start of a line as a string, not as something to run, so the path
// goes behind the call operator.
func powerShellCommand(binaryPath, agentSlug, goos string) string {
	return fmt.Sprintf("& %s ingest --agent %s", powerShellQuote(slashPath(binaryPath, goos)), agentSlug)
}

// shellWord writes path as one word of a command line. A path made only of
// characters that no shell treats specially is written as it is, so the
// command earlier releases wrote, which existing configs hold, does not
// change. Anything else is double-quoted, which sh, bash, zsh and cmd.exe all
// read as one word.
//
// Inside the quotes \ " $ and ` are escaped for sh and bash. cmd.exe does not
// read those escapes, but on Windows the path has no backslashes left (see
// slashPath), and " cannot appear in a Windows file name. A Windows path
// containing $, ` or % cannot be written for bash and cmd.exe at once; posthook
// writes it for bash.
func shellWord(path, goos string) string {
	path = slashPath(path, goos)
	if path != "" && strings.IndexFunc(path, func(r rune) bool { return !isShellSafe(r) }) < 0 {
		return path
	}
	return shDoubleQuote(path)
}

// slashPath writes a Windows path with forward slashes, which Windows,
// cmd.exe, PowerShell and Git Bash all accept, so that no shell can read a
// backslash in it as an escape. Other systems' paths are returned unchanged.
func slashPath(path, goos string) string {
	if goos == "windows" {
		return strings.ReplaceAll(path, `\`, "/")
	}
	return path
}

// isShellSafe reports whether r means nothing special to sh, bash, zsh or
// cmd.exe anywhere in a word.
func isShellSafe(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		return true
	}
	return strings.ContainsRune("_-./:@+", r)
}

// shDoubleQuote wraps s in double quotes for sh, escaping the four characters
// that keep a meaning inside them.
func shDoubleQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if strings.ContainsRune("\\\"$`", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// powerShellQuote wraps s in single quotes, inside which PowerShell expands
// nothing. A quote in s is doubled, and PowerShell counts the typographic
// single quotes (‘ ’ ‚ ‛) as quotes too, so those are doubled as well.
func powerShellQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		if strings.ContainsRune("'‘’‚‛", r) {
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	b.WriteByte('\'')
	return b.String()
}

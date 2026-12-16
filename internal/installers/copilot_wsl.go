package installers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/wslpath"
)

// GitHub Copilot in an editor on Windows, working in a project that lives in
// WSL.
//
// A JetBrains IDE on Windows opens such a project through
// \\wsl.localhost\<distro>\…, and its Copilot agent runs on the Windows side.
// It never reads ~/.copilot/hooks inside the distribution, so the hook
// posthook installs there does not fire, while git and the commits stay in
// WSL: the result was commits recorded with no AI lines at all.
//
// The fix is a hook on the Windows side whose command hands the event to
// posthook inside the distribution: wsl.exe passes stdin through, and ingest
// rewrites the Windows paths in the payload (ingest/wsl.go). It goes in two
// places, because which one a given editor reads is not the same everywhere:
//
//   - the Windows user's %USERPROFILE%\.copilot\hooks\, which Copilot CLI and
//     VS Code read (written by `posthook init`, and `posthook wsl-hooks`);
//   - a repository's .github/hooks/, the only place GitHub documents for
//     JetBrains IDEs (written by `posthook wsl-hooks --repo`).

// copilotBridgeHookTypes are the events the Windows-side hook registers.
// They are the camelCase names, the only ones JetBrains documents, and no
// more than the two it supports that posthook uses: postToolUse carries the
// edits, userPromptSubmitted the typed prompt (JetBrains has no end-of-turn
// event to read a transcript at). preToolUse is deliberately absent: a hook
// that fails there denies the tool call.
var copilotBridgeHookTypes = []string{"postToolUse", "userPromptSubmitted"}

const (
	copilotBridgeFile    = "posthook-wsl.json"
	copilotRepoHooksRel  = ".github/hooks/posthook.json"
	copilotExcludeLine   = "/" + copilotRepoHooksRel
	copilotExcludeHeader = "# posthook: this machine's Copilot hook file (posthook wsl-hooks --repo)"
	// copilotViaRepo is what a repository's hook file tells ingest about
	// itself (`posthook ingest --via`).
	copilotViaRepo = "repo"
)

// WSLBridge is the distribution a Windows-side hook forwards into.
type WSLBridge struct {
	// Distro is the distribution's name (WSL_DISTRO_NAME). Empty leaves the
	// choice to wsl.exe, which then uses the default distribution.
	Distro string
	// User is the Linux user posthook is installed for. Empty leaves it to
	// the distribution's default user.
	User string
	// Binary is posthook's path inside the distribution.
	Binary string
}

// args are the words of the forwarding command, before quoting.
func (b WSLBridge) args() (fixed []string, binary string) {
	fixed = []string{"wsl.exe"}
	if b.Distro != "" {
		fixed = append(fixed, "-d", b.Distro)
	}
	if b.User != "" {
		fixed = append(fixed, "-u", b.User)
	}
	// -e runs the binary directly, with no Linux shell in between to read
	// the arguments again.
	return append(fixed, "-e"), b.Binary
}

// Command is the forwarding command for cmd.exe and sh:
//
//	wsl.exe -d Ubuntu -u me -e /home/me/.local/bin/posthook ingest --agent github-copilot
func (b WSLBridge) Command() string {
	fixed, binary := b.args()
	words := make([]string, 0, len(fixed)+1)
	for _, w := range append(fixed, binary) {
		words = append(words, shellWord(w, "linux"))
	}
	return strings.Join(words, " ") + " ingest --agent " + copilotAgentSlug
}

// PowerShell is the same command for PowerShell, which Copilot runs a hook's
// "powershell" line in on Windows. Each word that varies is single-quoted,
// so nothing in a distribution, user or path name is expanded.
func (b WSLBridge) PowerShell() string {
	fixed, binary := b.args()
	words := []string{fixed[0]}
	for _, w := range fixed[1:] {
		if strings.HasPrefix(w, "-") {
			words = append(words, w)
			continue
		}
		words = append(words, powerShellQuote(w))
	}
	words = append(words, powerShellQuote(binary))
	return strings.Join(words, " ") + " ingest --agent " + copilotAgentSlug
}

// repoPowerShell is PowerShell for a repository's hook file, which says that
// it is one. An editor that reads both hook files delivers every tool call
// twice, and ingest can only tell that from two calls that look alike by
// knowing which file each delivery came through.
func (b WSLBridge) repoPowerShell() string {
	return b.PowerShell() + " --via " + copilotViaRepo
}

// check refuses a bridge posthook could not look after. It finds its own
// entries by the command they run, which has to be a binary named posthook: a
// hook to anything else could be written, but never refreshed, tested or
// removed again.
func (b WSLBridge) check(label string) error {
	if b.Binary == "" {
		return errors.New(label + ": no posthook binary path to forward to")
	}
	if !IsPosthookCommand(b.PowerShell(), copilotAgentSlug) || !IsPosthookCommand(b.Command(), copilotAgentSlug) {
		return fmt.Errorf("%s: the binary to forward to has to be named posthook, and %s is not: posthook finds its own hook by that name, and could not update, test or remove this one", label, b.Binary)
	}
	return nil
}

// powerShellQuotes are the characters PowerShell reads as a single quote,
// which powerShellQuote doubles inside a quoted word.
const powerShellQuotes = "'‘’‚‛"

// splitPowerShellWords splits a command made of bare words and single-quoted
// ones, the two kinds PowerShell writes, and takes the quoting off.
func splitPowerShellWords(line string) ([]string, bool) {
	var words []string
	rs := []rune(line)
	for i := 0; i < len(rs); {
		if rs[i] == ' ' {
			i++
			continue
		}
		var w strings.Builder
		if rs[i] != '\'' {
			for ; i < len(rs) && rs[i] != ' '; i++ {
				if strings.ContainsRune(powerShellQuotes, rs[i]) {
					return nil, false
				}
				w.WriteRune(rs[i])
			}
			words = append(words, w.String())
			continue
		}
		closed := false
		for i++; i < len(rs) && !closed; {
			r := rs[i]
			switch {
			case !strings.ContainsRune(powerShellQuotes, r):
				w.WriteRune(r)
				i++
			case i+1 < len(rs) && rs[i+1] == r:
				w.WriteRune(r)
				i += 2
			case r == '\'':
				closed = true
				i++
			default:
				return nil, false
			}
		}
		if !closed {
			return nil, false
		}
		words = append(words, w.String())
	}
	return words, true
}

// bridgeFromPowerShell reads a forwarding command back into the bridge that
// wrote it. ok is false for anything but a line posthook writes itself,
// character for character: `posthook wsl-hooks --test` runs the line as it
// stands, and a command that merely mentions posthook could do anything.
func bridgeFromPowerShell(line string) (b WSLBridge, ok bool) {
	words, split := splitPowerShellWords(line)
	if !split || len(words) == 0 || words[0] != "wsl.exe" {
		return WSLBridge{}, false
	}
	i := 1
	if i+1 < len(words) && words[i] == "-d" {
		b.Distro = words[i+1]
		i += 2
	}
	if i+1 < len(words) && words[i] == "-u" {
		b.User = words[i+1]
		i += 2
	}
	if i+1 >= len(words) || words[i] != "-e" {
		return WSLBridge{}, false
	}
	b.Binary = words[i+1]
	if b.check("") != nil || (line != b.PowerShell() && line != b.repoPowerShell()) {
		return WSLBridge{}, false
	}
	return b, true
}

// userEntry is the hook entry for the Windows user's hook directory, which
// only Windows programs read.
func (b WSLBridge) userEntry() map[string]any {
	return map[string]any{
		"type":       "command",
		"command":    b.Command(),
		"powershell": b.PowerShell(),
		"timeoutSec": copilotHookTimeoutSec,
	}
}

// repoEntry is the hook entry for a repository's .github/hooks. Copilot
// inside the distribution reads that directory too, and already reports
// through ~/.copilot/hooks there, so its "bash" line does nothing: only an
// agent on Windows, which runs the "powershell" line, is forwarded.
func (b WSLBridge) repoEntry() map[string]any {
	return map[string]any{
		"type":       "command",
		"bash":       ":",
		"powershell": b.repoPowerShell(),
		"timeoutSec": copilotHookTimeoutSec,
	}
}

// CopilotWSLBridgePath is posthook's hook file in the Windows user's Copilot
// directory, given that user's profile directory as a path inside WSL.
func CopilotWSLBridgePath(windowsHome string) string {
	return filepath.Join(windowsHome, ".copilot", "hooks", copilotBridgeFile)
}

// DetectCopilotOnWindows reports whether GitHub Copilot has been used on the
// Windows side: Copilot CLI leaves %USERPROFILE%\.copilot, the JetBrains
// plugin %LOCALAPPDATA%\github-copilot, and VS Code's Copilot Chat
// globalStorage\github.copilot-chat in its user directory under %APPDATA%.
// VS Code is not known to create .copilot by itself, so it is looked for
// where DetectCopilot finds it on Windows itself; as there, a VS Code with no
// Copilot Chat does not count. Both AppData directories are taken at their
// default places under the profile.
func DetectCopilotOnWindows(windowsHome string) bool {
	dirs := []string{
		filepath.Join(windowsHome, ".copilot"),
		filepath.Join(windowsHome, "AppData", "Local", "github-copilot"),
	}
	for _, product := range []string{"Code", "Code - Insiders"} {
		dirs = append(dirs, filepath.Join(windowsHome, "AppData", "Roaming", product, "User", "globalStorage", "github.copilot-chat"))
	}
	for _, dir := range dirs {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// InstallCopilotWSLBridge writes the forwarding hook into the Windows user's
// Copilot hook directory.
func InstallCopilotWSLBridge(windowsHome string, b WSLBridge) (Result, error) {
	if err := b.check("GitHub Copilot on Windows"); err != nil {
		return Result{}, err
	}
	path := CopilotWSLBridgePath(windowsHome)
	changed, err := mergeCopilotHookFile(path, copilotBridgeHookTypes, b.userEntry)
	if err != nil {
		return Result{}, err
	}
	msg := "GitHub Copilot on Windows: already up to date"
	if changed {
		msg = fmt.Sprintf("GitHub Copilot on Windows: hooks installed in %s", path)
	}
	return Result{Changed: changed, Path: path, Message: msg}, nil
}

// UninstallCopilotWSLBridge removes the forwarding hook from the Windows
// user's Copilot hook directory, and the directories it was written into if
// they are now empty. `posthook wsl-hooks` installs with no Copilot on the
// Windows side and creates .copilot to do it, the directory
// DetectCopilotOnWindows takes as a sign of Copilot CLI: left behind, it
// would have the next `posthook init` find a Copilot that was never there.
func UninstallCopilotWSLBridge(windowsHome string) (Result, error) {
	path := CopilotWSLBridgePath(windowsHome)
	res, err := removeCopilotHookFile(path, "GitHub Copilot on Windows")
	if err != nil {
		return Result{}, err
	}
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
		// os.Remove only removes an empty directory, which is the point.
		_ = os.Remove(filepath.Dir(path))
		_ = os.Remove(filepath.Dir(filepath.Dir(path)))
	}
	return res, nil
}

// CopilotRepoHooksPath is posthook's hook file in a repository.
func CopilotRepoHooksPath(repoRoot string) string {
	return filepath.Join(repoRoot, filepath.FromSlash(copilotRepoHooksRel))
}

// InstallCopilotRepoHooks writes the forwarding hook into a repository's
// .github/hooks, where a JetBrains IDE reads hooks from.
//
// The file names this machine's distribution, user and binary, so it is
// not something to commit: it is added to the repository's own
// .git/info/exclude, and a repository that already tracks a file of that
// name is left alone. So is one whose own ignore rules bring the file back
// in, since git would then offer it for commit whatever info/exclude says.
// The rule is settled before the file is written, so a refusal leaves no
// hook file behind.
func InstallCopilotRepoHooks(repoRoot string, b WSLBridge) (Result, error) {
	if err := b.check("GitHub Copilot repository hooks"); err != nil {
		return Result{}, err
	}
	if gitx.FindRepoRoot(repoRoot) == "" {
		return Result{}, fmt.Errorf("%s is not inside a git repository", repoRoot)
	}
	path := CopilotRepoHooksPath(repoRoot)
	if CopilotRepoHooksCommitted(repoRoot) {
		return Result{}, fmt.Errorf("%s is committed in this repository; posthook will not overwrite a shared hook file", path)
	}
	excluded, err := setCopilotRepoExclude(repoRoot, true)
	if err != nil {
		return Result{}, fmt.Errorf("could not keep %s out of git, so it was not written: %w", path, err)
	}
	undoExclude := func() {
		if excluded {
			_, _ = setCopilotRepoExclude(repoRoot, false)
		}
	}
	if rule, reincluded := copilotRepoHooksReincluded(repoRoot); reincluded {
		undoExclude()
		return Result{}, fmt.Errorf("%s was not written: this repository's ignore rule %s brings it back in, so git would offer it for commit, and it names this machine's distribution, user and binary", path, rule)
	}
	changed, err := mergeCopilotHookFile(path, copilotBridgeHookTypes, b.repoEntry)
	if err != nil {
		// A merge that fails has not touched the file: it is read first and
		// replaced in one step. So the rule this run added goes too, and git
		// shows whatever is there, a file of the user's that would not
		// parse for one, as it did before.
		undoExclude()
		return Result{}, err
	}
	msg := "GitHub Copilot repository hooks: already up to date"
	if changed || excluded {
		msg = fmt.Sprintf("GitHub Copilot repository hooks: installed in %s (kept out of git by .git/info/exclude)", path)
	}
	return Result{Changed: changed || excluded, Path: path, Message: msg}, nil
}

// UninstallCopilotRepoHooks removes the forwarding hook from a repository,
// the directories it created if they are now empty, and its exclude line. A
// committed hook file is not posthook's and is left alone.
func UninstallCopilotRepoHooks(repoRoot string) (Result, error) {
	path := CopilotRepoHooksPath(repoRoot)
	if CopilotRepoHooksCommitted(repoRoot) {
		return Result{Path: path, Message: "GitHub Copilot repository hooks: the file is committed, left alone"}, nil
	}
	res, err := removeCopilotHookFile(path, "GitHub Copilot repository hooks")
	if err != nil {
		return Result{}, err
	}
	fileGone := false
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
		fileGone = true
		// os.Remove only removes an empty directory, which is the point.
		_ = os.Remove(filepath.Dir(path))
		_ = os.Remove(filepath.Dir(filepath.Dir(path)))
	}
	// The exclude line goes whether or not the file does. A file that was
	// there before posthook merged into it is the user's alone again once
	// posthook's entries are out, and git has to show it to them as it did.
	// It stays while another working tree of the repository still has
	// posthook's hook file: they all share one info/exclude.
	if copilotHookInAWorktree(repoRoot) {
		return res, nil
	}
	if unexcluded, err := setCopilotRepoExclude(repoRoot, false); err == nil && unexcluded {
		res.Changed = true
		if !fileGone {
			res.Message += "; the file is no longer kept out of git"
		}
	}
	return res, nil
}

// CopilotRepoHooksCommitted reports whether the repository has the hook file
// under version control. Such a file came with the repository: it is not the
// one posthook writes, and is neither changed nor run.
func CopilotRepoHooksCommitted(repoRoot string) bool {
	_, err := gitx.Output(repoRoot, "ls-files", "--error-unmatch", "--", copilotRepoHooksRel)
	return err == nil
}

// ignoreRuleLine reads one line of `git check-ignore -v`:
// <source>:<line number>:<pattern>, a tab, the path.
var ignoreRuleLine = regexp.MustCompile(`^(.*?):\d+:(.*)\t`)

// copilotRepoHooksReincluded reports whether the rule that decides the hook
// file's fate is one that brings it back in (a ! pattern), and names it. A
// .gitignore outranks info/exclude, so a repository that shares its own hook
// files with `!/.github/hooks/*.json` would have git offer posthook's too.
func copilotRepoHooksReincluded(repoRoot string) (rule string, reincluded bool) {
	// --no-index: the answer is wanted for a file that is not tracked. The
	// output is read and the exit status is not: git reports a ! match as
	// "not ignored" in some versions and as a match in others.
	out, _ := gitx.Output(repoRoot, "check-ignore", "-v", "--no-index", "--", copilotRepoHooksRel)
	m := ignoreRuleLine.FindStringSubmatch(string(out))
	if m == nil || !strings.HasPrefix(m[2], "!") {
		return "", false
	}
	return fmt.Sprintf("%s (in %s)", m[2], m[1]), true
}

// hasPosthookCopilotEntry reports whether the Copilot hook file at path
// carries an entry of posthook's.
func hasPosthookCopilotEntry(path string) bool {
	doc, err := ReadJSONOrEmpty(path)
	if err != nil {
		return false
	}
	hooksObj, _ := doc["hooks"].(map[string]any)
	for _, v := range hooksObj {
		arr, _ := v.([]any)
		for _, h := range arr {
			if hm, ok := h.(map[string]any); ok && isPosthookCopilotEntry(hm) {
				return true
			}
		}
	}
	return false
}

// copilotHookInAWorktree reports whether any working tree of the repository
// has posthook's hook file. Asked once repoRoot's own is out, that is whether
// another one still needs the rule.
func copilotHookInAWorktree(repoRoot string) bool {
	for _, line := range strings.Split(gitx.Run(repoRoot, "worktree", "list", "--porcelain"), "\n") {
		if dir, ok := strings.CutPrefix(line, "worktree "); ok && hasPosthookCopilotEntry(CopilotRepoHooksPath(dir)) {
			return true
		}
	}
	return false
}

// setCopilotRepoExclude adds posthook's rule to, or takes it out of, the
// repository's info/exclude, and reports whether the file changed. The rule
// is posthook's when it stands under posthook's own comment line. A rule the
// user wrote themselves does the same job, so none is added beside it, and it
// is never taken out.
func setCopilotRepoExclude(repoRoot string, present bool) (bool, error) {
	rel := gitx.Run(repoRoot, "rev-parse", "--git-path", "info/exclude")
	if rel == "" {
		return false, errors.New("git did not say where info/exclude is")
	}
	path := rel
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoRoot, path)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	var kept []string
	ours, theirs := false, false
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == copilotExcludeHeader && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == copilotExcludeLine {
			ours = true
			i++ // the rule under the comment
			continue
		}
		if line == copilotExcludeLine {
			theirs = true
		}
		kept = append(kept, lines[i])
	}
	if present && (ours || theirs) || !present && !ours {
		return false, nil
	}
	if len(data) == 0 {
		kept = nil
	}
	if present {
		kept = append(kept, copilotExcludeHeader, copilotExcludeLine)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	out := strings.Join(kept, "\n")
	if out != "" {
		out += "\n"
	}
	return true, os.WriteFile(path, []byte(out), 0o644)
}

// CopilotHookPowerShell returns the "powershell" line of posthook's entry in
// a Copilot hook file, the command a Windows agent runs. ok is false when the
// file has no such entry. Only a line posthook writes itself counts: the
// self-test runs what this returns.
func CopilotHookPowerShell(path string) (string, bool) {
	line, _, ok := copilotHookBridge(path)
	return line, ok
}

// CopilotHookBridge returns the distribution, user and binary that posthook's
// entry in a Copilot hook file forwards to.
func CopilotHookBridge(path string) (WSLBridge, bool) {
	_, b, ok := copilotHookBridge(path)
	return b, ok
}

func copilotHookBridge(path string) (string, WSLBridge, bool) {
	doc, err := ReadJSONOrEmpty(path)
	if err != nil {
		return "", WSLBridge{}, false
	}
	hooksObj, _ := doc["hooks"].(map[string]any)
	for _, hookType := range copilotBridgeHookTypes {
		arr, _ := hooksObj[hookType].([]any)
		for _, h := range arr {
			hm, ok := h.(map[string]any)
			if !ok || !isPosthookCopilotEntry(hm) {
				continue
			}
			line, _ := hm["powershell"].(string)
			if b, ok := bridgeFromPowerShell(line); ok {
				return line, b, true
			}
		}
	}
	return "", WSLBridge{}, false
}

// windowsHomeEnv names a variable that sets the Windows profile directory
// outright, for a machine where it cannot be asked for.
const windowsHomeEnv = "POSTHOOK_WINDOWS_HOME"

// WindowsProfileDir returns the Windows user's profile directory
// (%USERPROFILE%) as a path inside this distribution, by asking cmd.exe
// through WSL's interop.
//
// override, when set, is used instead: the directory as Windows or as WSL
// writes it. POSTHOOK_WINDOWS_HOME does the same for a run that takes no flag.
func WindowsProfileDir(env wslpath.Env, override string) (string, error) {
	if override == "" {
		override = os.Getenv(windowsHomeEnv)
	}
	if override != "" {
		return checkedProfileDir(override, env)
	}
	out, err := runWindowsCommand(env, "cmd.exe", filepath.Join("Windows", "System32", "cmd.exe"),
		// /d skips AutoRun commands, /u makes echo write UTF-16, so a profile
		// name outside the console's code page survives.
		"/d", "/u", "/c", "echo %USERPROFILE%")
	if err != nil {
		return "", fmt.Errorf("could not ask Windows for the profile directory (is WSL interop on?): %w", err)
	}
	return parseWindowsProfile(out, env)
}

// parseWindowsProfile reads cmd.exe's answer to `echo %USERPROFILE%`.
func parseWindowsProfile(out []byte, env wslpath.Env) (string, error) {
	answer := strings.TrimSpace(decodeConsole(out))
	if answer == "" || strings.Contains(answer, "%") {
		return "", fmt.Errorf("Windows did not give a profile directory (got %q)", answer)
	}
	return checkedProfileDir(answer, env)
}

func checkedProfileDir(dir string, env wslpath.Env) (string, error) {
	if linux, ok := env.ToLinux(dir); ok {
		dir = linux
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the Windows profile directory %q is not a path this distribution can reach", dir)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("the Windows profile directory %s is not reachable from this distribution", dir)
	}
	return dir, nil
}

// decodeConsole decodes cmd.exe /u output, which is UTF-16LE, and passes
// anything else through as it is.
func decodeConsole(out []byte) string {
	if len(out) < 2 || len(out)%2 != 0 || !bytes.Contains(out, []byte{0}) {
		return string(out)
	}
	units := make([]uint16, 0, len(out)/2)
	for i := 0; i+1 < len(out); i += 2 {
		units = append(units, uint16(out[i])|uint16(out[i+1])<<8)
	}
	if len(units) > 0 && units[0] == 0xFEFF {
		units = units[1:]
	}
	return string(utf16.Decode(units))
}

// RunWindowsPowerShell runs one line in Windows PowerShell, as an agent on
// Windows runs a hook, with stdin fed to it, and returns what it printed.
// dir is the directory to start it in; empty means the Windows system drive.
func RunWindowsPowerShell(env wslpath.Env, line, dir string, stdin []byte) ([]byte, error) {
	return runWindowsProgram(env, "powershell.exe",
		filepath.Join("Windows", "System32", "WindowsPowerShell", "v1.0", "powershell.exe"),
		dir, stdin, "-NoProfile", "-NonInteractive", "-Command", line)
}

func runWindowsCommand(env wslpath.Env, name, underSystemDrive string, args ...string) ([]byte, error) {
	return runWindowsProgram(env, name, underSystemDrive, "", nil, args...)
}

// runWindowsProgram starts a Windows program from inside WSL. It is looked up
// on PATH first and then on the C: drive, since a distribution can be set not
// to append the Windows PATH. Started from a Linux directory a Windows
// program complains about, or cannot use, a UNC working directory, so unless
// the caller names one it starts on the system drive.
func runWindowsProgram(env wslpath.Env, name, underSystemDrive, dir string, stdin []byte, args ...string) ([]byte, error) {
	root := env.AutomountRoot
	if root == "" {
		root = wslpath.DefaultAutomountRoot
	}
	systemDrive := filepath.Join(root, "c")
	program, err := exec.LookPath(name)
	if err != nil {
		program = filepath.Join(systemDrive, underSystemDrive)
		if _, statErr := os.Stat(program); statErr != nil {
			return nil, fmt.Errorf("%s not found on PATH or at %s", name, program)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	if dir == "" {
		if _, err := os.Stat(systemDrive); err == nil {
			cmd.Dir = systemDrive
		}
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(decodeConsole(stderr.Bytes())))
	}
	return out, nil
}

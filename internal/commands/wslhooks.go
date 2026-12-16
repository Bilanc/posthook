package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/ingest"
	"github.com/bilanc/posthook/internal/installers"
	"github.com/bilanc/posthook/internal/logx"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/wslpath"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var errNotWSL = errors.New("posthook wsl-hooks only applies inside WSL: it forwards hooks from an editor on Windows into the distribution posthook runs in")

type wslHooksOptions struct {
	repo        string
	bin         string
	windowsHome string
	remove      bool
	test        bool
}

func newWSLHooksCmd() *cobra.Command {
	var o wslHooksOptions
	cmd := &cobra.Command{
		Use:   "wsl-hooks",
		Short: "Forward GitHub Copilot hooks from an editor on Windows into this WSL distribution",
		Long: `An editor on Windows (a JetBrains IDE, VS Code without the WSL extension)
can open a project that lives in WSL. Its Copilot agent then runs on the
Windows side and never reads the hook posthook installs inside the
distribution, so its edits go unrecorded.

This command, run inside WSL, writes a hook on the Windows side whose command
hands each event to posthook in this distribution:

  posthook wsl-hooks                write it to %USERPROFILE%\.copilot\hooks\
                                    (also done by posthook init when Copilot
                                    is found on the Windows side)
  posthook wsl-hooks --repo <path>  write it to <path>/.github/hooks/, where
                                    JetBrains IDEs read hooks from; the file
                                    is for this machine and kept out of git
  posthook wsl-hooks --test         run the installed hook the way an agent
                                    on Windows would and check the event
                                    arrives here unchanged
  posthook wsl-hooks --remove       take the hook out again

--repo, --test and --remove combine: --repo . --test tests that repository's
hook file.

Restart the editor after installing: it reads hooks when it starts.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runWSLHooks(o) },
	}
	cmd.Flags().StringVar(&o.repo, "repo", "", "Write the hook into this repository's .github/hooks instead of the Windows user's hook directory")
	cmd.Flags().BoolVar(&o.remove, "remove", false, "Remove the hook instead of installing it")
	cmd.Flags().BoolVar(&o.test, "test", false, "Run the installed hook from Windows PowerShell and check the event reaches posthook unchanged")
	cmd.Flags().StringVar(&o.windowsHome, "windows-home", "", `The Windows user's profile directory, when it cannot be detected (C:\Users\me or /mnt/c/Users/me)`)
	cmd.Flags().StringVar(&o.bin, "bin", "", "Override the posthook binary path written into the hook")
	return cmd
}

// wslHookTarget is one of the two places the forwarding hook can live.
type wslHookTarget struct {
	path      string // the hook file
	startDir  string // where an agent would be when it runs the hook; "" for the Windows side
	install   func(installers.WSLBridge) (installers.Result, error)
	uninstall func() (installers.Result, error)
}

func runWSLHooks(o wslHooksOptions) error {
	env, ok := wslpath.Detect()
	if !ok {
		return errNotWSL
	}
	if o.remove && o.test {
		return errors.New("--remove and --test cannot be combined")
	}
	target, err := o.target(env)
	if err != nil {
		return err
	}
	switch {
	case o.remove:
		res, err := target.uninstall()
		if err != nil {
			return err
		}
		logx.Info(res.Message)
		return nil
	case o.test:
		return testWSLHook(env, target)
	}

	binaryPath := o.bin
	if binaryPath == "" {
		binaryPath = installers.DetectBinaryPath()
	}
	bridge := wslBridge(env, binaryPath)
	res, err := target.install(bridge)
	if err != nil {
		return err
	}
	logx.Info(res.Message)
	logx.Infof("  On Windows it runs: %s", bridge.PowerShell())
	logx.Info("  Restart the editor so it loads the hook, then check with: posthook wsl-hooks --test" + repoFlagEcho(o.repo))
	return nil
}

func repoFlagEcho(repo string) string {
	if repo == "" {
		return ""
	}
	return " --repo " + repo
}

func (o wslHooksOptions) target(env wslpath.Env) (wslHookTarget, error) {
	if o.repo != "" {
		abs, err := filepath.Abs(o.repo)
		if err != nil {
			return wslHookTarget{}, err
		}
		root := gitx.FindRepoRoot(abs)
		if root == "" {
			return wslHookTarget{}, fmt.Errorf("%s is not inside a git repository", abs)
		}
		return wslHookTarget{
			path:     installers.CopilotRepoHooksPath(root),
			startDir: root,
			install: func(b installers.WSLBridge) (installers.Result, error) {
				res, err := installers.InstallCopilotRepoHooks(root, b)
				if err == nil {
					rememberRepo(root)
				}
				return res, err
			},
			uninstall: func() (installers.Result, error) { return installers.UninstallCopilotRepoHooks(root) },
		}, nil
	}
	home, err := installers.WindowsProfileDir(env, o.windowsHome)
	if err != nil {
		return wslHookTarget{}, fmt.Errorf("%w; pass --windows-home, or use --repo <path> to install into one repository", err)
	}
	return wslHookTarget{
		path: installers.CopilotWSLBridgePath(home),
		install: func(b installers.WSLBridge) (installers.Result, error) {
			return installers.InstallCopilotWSLBridge(home, b)
		},
		uninstall: func() (installers.Result, error) { return installers.UninstallCopilotWSLBridge(home) },
	}, nil
}

// rememberRepo records root in the store, as `posthook track` does. The hook
// file can be all posthook ever leaves in a repository (no commit seen, no
// agent event yet), and `posthook uninstall` only sweeps the repositories the
// store knows: without this the file would stay behind, pointing at a binary
// that is gone. Best-effort.
func rememberRepo(root string) {
	db, err := store.Open()
	if err == nil {
		_, err = db.EnsureRepository(root)
	}
	if err != nil {
		logx.Debugf("wsl-hooks: register %s: %v", root, err)
	}
}

// wslBridge describes this distribution to a Windows-side hook: its name, the
// Linux user posthook is installed for, and the binary to run.
func wslBridge(env wslpath.Env, binaryPath string) installers.WSLBridge {
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return installers.WSLBridge{Distro: env.Distro, User: name, Binary: binaryPath}
}

// wslBridgeInitLine installs the Windows-side hook during `posthook init` when
// Copilot has been used over there, and returns the line init prints. It never
// fails init: a distribution with interop turned off simply has no Windows
// side to install into.
func wslBridgeInitLine(env wslpath.Env, binaryPath string) string {
	const label = "GitHub Copilot on Windows: "
	home, err := installers.WindowsProfileDir(env, "")
	if err != nil {
		return label + "skipped, " + err.Error()
	}
	if !installers.DetectCopilotOnWindows(home) {
		return label + "not detected, skipping (posthook wsl-hooks installs its hook anyway)"
	}
	res, err := installers.InstallCopilotWSLBridge(home, wslBridge(env, binaryPath))
	if err != nil {
		return label + err.Error()
	}
	return res.Message
}

// wslBridgeTrace is the Windows-side hook as `posthook uninstall` sees it. ok
// is false outside WSL and when no such hook is installed.
func wslBridgeTrace() (agentTrace, bool) {
	env, ok := wslpath.Detect()
	if !ok {
		return agentTrace{}, false
	}
	home, err := installers.WindowsProfileDir(env, "")
	if err != nil {
		return agentTrace{}, false
	}
	path := installers.CopilotWSLBridgePath(home)
	if !fileMentionsIngest(path) {
		return agentTrace{}, false
	}
	return agentTrace{
		name:      "GitHub Copilot on Windows",
		path:      path,
		uninstall: func() (installers.Result, error) { return installers.UninstallCopilotWSLBridge(home) },
	}, true
}

// sweepCopilotRepoHooks removes the hook file `posthook wsl-hooks --repo`
// wrote from every repository that has one, and returns how many it removed.
func sweepCopilotRepoHooks(repos []string) int {
	removed := 0
	for _, root := range repos {
		if !fileMentionsIngest(installers.CopilotRepoHooksPath(root)) {
			continue
		}
		res, err := installers.UninstallCopilotRepoHooks(root)
		if err != nil {
			logx.Warnf("%s: Copilot hook file: %v", root, err)
			continue
		}
		if res.Changed {
			removed++
		}
	}
	return removed
}

// testWSLHook runs the installed hook the way an agent on Windows does: the
// hook file's own "powershell" line, in Windows PowerShell, with an event on
// stdin. The event is marked as a self-test, so posthook writes down what
// reached it instead of storing it, and the two are compared here.
//
// It covers everything between the agent and posthook: PowerShell reading the
// line, wsl.exe finding the distribution, user and binary, stdin crossing
// over byte for byte. What it cannot cover is the agent itself, whether the
// editor loads the file and fires the hook at all.
func testWSLHook(env wslpath.Env, target wslHookTarget) error {
	line, ok := installers.CopilotHookPowerShell(target.path)
	if !ok {
		return fmt.Errorf("%s has no posthook hook to test; install it first with posthook wsl-hooks", target.path)
	}
	nonce := uuid.NewString()
	// Non-ASCII text on purpose: a pipe that re-encodes it shows up as a
	// payload that no longer matches.
	sent, err := json.Marshal(map[string]any{
		ingest.SelfTestKey: nonce,
		"sessionId":        "posthook-selftest",
		"toolName":         "create_file",
		"toolArgs":         map[string]any{"filePath": `C:\selftest\naïve café ✓ 日本.txt`, "content": "é\n"},
	})
	if err != nil {
		return err
	}
	reportPath := ingest.SelfTestReportPath(nonce)
	defer os.Remove(reportPath)

	fmt.Printf("Hook file:   %s\n", target.path)
	fmt.Printf("Runs:        %s\n", line)

	out, runErr := installers.RunWindowsPowerShell(env, line, target.startDir, sent)
	if runErr != nil {
		fmt.Printf("PowerShell:  FAILED: %v\n", runErr)
	} else {
		fmt.Println("PowerShell:  ran the command")
	}
	if text := strings.TrimSpace(string(out)); text != "" {
		fmt.Printf("  it printed: %s\n", text)
	}

	data, readErr := os.ReadFile(reportPath)
	if readErr != nil {
		fmt.Println("Reached posthook in WSL:  NO")
		return errors.New("the hook did not reach posthook in this distribution")
	}
	var report ingest.SelfTestReport
	if err := json.Unmarshal(data, &report); err != nil {
		return fmt.Errorf("could not read the self-test report: %w", err)
	}
	fmt.Printf("Reached posthook in WSL:  yes (distribution %q, working directory %s)\n", report.WSLDistro, report.Cwd)
	if !bytes.Equal(report.Payload, sent) {
		fmt.Printf("Event arrived unchanged:  NO (sent %d bytes, got %d)\n", len(sent), len(report.Payload))
		fmt.Printf("  sent: %s\n  got:  %s\n", sent, report.Payload)
		return errors.New("the event was altered on its way into the distribution")
	}
	fmt.Println("Event arrived unchanged:  yes")
	if runErr != nil {
		return errors.New("the event arrived, but PowerShell reported a failure an agent may treat as a failed hook")
	}
	fmt.Println("OK. What this cannot show is whether the editor fires the hook: use Copilot once, then look at posthook status.")
	return nil
}

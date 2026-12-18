// Package commands provides cobra command implementations for the posthook
// CLI. The package is intentionally thin — most logic lives in dedicated
// packages (store, ingest, installers, proxy) and commands wires them up to
// cobra and handles argv/flag plumbing.
package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bilanc/posthook/internal/installers"
	"github.com/bilanc/posthook/internal/logx"
	"github.com/bilanc/posthook/internal/notes"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/wslpath"

	"github.com/spf13/cobra"
)

func newInitCmd() *cobra.Command {
	var binFlag string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Install agent hooks + git shadow",
		Long:  "Install hooks for every detected AI agent, install the git shadow, and set up the global git template as a fallback.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInit(binFlag)
		},
	}
	cmd.Flags().StringVar(&binFlag, "bin", "", "Override the posthook binary path written into hook configs")
	return cmd
}

func runInit(binFlag string) error {
	// Ensure ~/.posthook/ + DB exist before any installer touches them.
	if _, err := store.Open(); err != nil {
		return err
	}

	binaryPath := binFlag
	if binaryPath == "" {
		binaryPath = installers.DetectBinaryPath()
	}
	logx.Infof("Using binary path: %s", binaryPath)
	logx.Info("")

	type installEntry struct {
		name    string
		detect  func() bool
		install func() (installers.Result, error)
	}
	entries := []installEntry{
		{"Claude Code", installers.DetectClaudeCode, func() (installers.Result, error) { return installers.InstallClaudeCodeHooks(binaryPath) }},
		{"Cursor", installers.DetectCursor, func() (installers.Result, error) { return installers.InstallCursorHooks(binaryPath) }},
		{"Codex CLI", installers.DetectCodex, func() (installers.Result, error) { return installers.InstallCodexHooks(binaryPath) }},
		{"GitHub Copilot", installers.DetectCopilot, func() (installers.Result, error) { return installers.InstallCopilotHooks(binaryPath) }},
		{"Pi", installers.DetectPi, func() (installers.Result, error) { return installers.InstallPiExtension(binaryPath) }},
	}

	logx.Info("AI agent hooks:")
	var results []installers.Result
	for _, e := range entries {
		if !e.detect() {
			logx.Infof("  %s: not detected, skipping", e.name)
			continue
		}
		res, err := e.install()
		if err != nil {
			logx.Warnf("%s: %v", e.name, err)
			continue
		}
		results = append(results, res)
	}
	for _, r := range results {
		logx.Infof("  %s", r.Message)
	}
	// Inside WSL an editor on Windows can be working in this distribution's
	// projects; its Copilot agent runs over there and needs a hook of its own
	// that forwards here (wslhooks.go).
	if wslEnv, ok := wslpath.Detect(); ok {
		logx.Infof("  %s", wslBridgeInitLine(wslEnv, binaryPath))
	}
	logx.Info("")

	// Git shadow — primary mechanism for commit capture across all repos.
	logx.Info("Git shadow:")
	if err := runInstallShadow(); errors.Is(err, errShadowOnWindows) {
		logx.Infof("  %v", err)
	} else if err != nil {
		logx.Warnf("shadow install failed: %v", err)
		logx.Warn("Falling back to per-repo hooks only. Use `posthook track <path>` for each repo, or fix the shadow and re-run `posthook install-shadow`.")
	}
	logx.Info("")

	// templateDir fallback for new repos.
	logx.Info("Git template (fallback for new repos):")
	res, err := installers.InstallGlobalGitTemplate(binaryPath)
	if err != nil {
		logx.Warnf("Git template: %v", err)
	} else {
		logx.Infof("  %s", res.Message)
	}
	logx.Info("")

	// Existing repos, where there is no shadow to see their commits: the
	// ones posthook already knows get the hook now, the others when an agent
	// first works in them.
	if installers.AutoTrackEnabled() {
		logx.Info("Existing repositories:")
		logx.Infof("  %s", trackKnownRepos(binaryPath))
		logx.Info("")
	}

	// Existing repos: posthook <= 0.3.0 wrote a notes fetch refspec that
	// makes a bare `git fetch` / `git pull` fail until the remote has notes.
	// The git shadow repairs a repo the next time git runs there; the repos
	// we already know about are fixed here so the hook-only fallback install
	// (no shadow) is covered too. install.sh runs init on every upgrade.
	repairKnownRepos()

	// Bring the web dashboard up in the background (best-effort; never fails init).
	logx.Info("Web dashboard:")
	autostartDashboard()
	logx.Info("")

	if installers.AutoTrackEnabled() {
		logx.Info("Done. An existing repo is tracked the first time an agent works in it.")
		logx.Info("Track one now with: posthook track <path>")
		logx.Info("Verify with:        posthook status")
		return nil
	}
	logx.Info("Done. Track existing repos with: posthook track <path>")
	logx.Info("Verify with:                     posthook status")
	return nil
}

// trackKnownRepos puts the post-commit hook into the repositories posthook
// has already recorded something for, and says what it did in one line. It
// is the same step an agent event takes for its repository
// (installers.TrackRepo), done at install and update time for the ones
// already in the store, so that an update does not wait for the next agent
// event in each. A repository with a hook of its own, or with core.hooksPath
// set, is left as it is.
func trackKnownRepos(binaryPath string) string {
	db, err := store.Open()
	if err != nil {
		return "skipped: " + err.Error()
	}
	roots, err := db.RepositoryRoots()
	if err != nil {
		return "skipped: " + err.Error()
	}
	known, installed, present, left := 0, 0, 0, 0
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
			continue
		}
		known++
		state, err := installers.TrackRepo(root, binaryPath)
		switch {
		case err != nil:
			logx.Warnf("%s: %v", root, err)
			left++
		case state == installers.TrackInstalled:
			installed++
		case state.Tracked():
			present++
		default:
			left++
		}
	}
	const later = "a repo gets the post-commit hook the first time an agent works in it"
	if known == 0 {
		return "none recorded yet; " + later
	}
	msg := fmt.Sprintf("post-commit hook installed in %d, already in %d", installed, present)
	if left > 0 {
		msg += fmt.Sprintf(", %d left as they are (see `posthook status`)", left)
	}
	return msg + "; " + later
}

// repairKnownRepos runs notes.RepairRefspec over every repo in the store.
// Best-effort and quiet: paths that no longer exist are skipped.
func repairKnownRepos() {
	db, err := store.Open()
	if err != nil {
		return
	}
	roots, err := db.RepositoryRoots()
	if err != nil {
		logx.Debugf("init: list repositories: %v", err)
		return
	}
	repaired := 0
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
			continue
		}
		if notes.RepairRefspec(root, "") {
			repaired++
		}
	}
	if repaired > 0 {
		logx.Infof("Notes transport: repaired the fetch refspec in %d existing repo(s)", repaired)
		logx.Info("")
	}
}

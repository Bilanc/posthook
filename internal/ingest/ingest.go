// Package ingest is the core data-capture path: it consumes agent hook
// payloads (from stdin) and git-commit metadata (from arguments), writes
// events + sessions + commits + line ranges to the store, and produces the
// refs/notes/posthook payload that ships attribution across clones.
//
// Lives in its own package so both the CLI (commands.IngestAgentEvent et al.)
// and the git shadow proxy can call it without an import cycle.
package ingest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bilanc/posthook/internal/config"
	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/lineranges"
	"github.com/bilanc/posthook/internal/logx"
	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/spool"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/transcript"
	"github.com/bilanc/posthook/internal/wslpath"
	"github.com/google/uuid"
)

var editTools = map[string]bool{
	"Edit": true, "Write": true, "MultiEdit": true,
}

// promptsFromTranscript are the agents that send a prompt-submit hook and
// whose typed prompts are read from their transcript when a turn ends. The
// hook from one of them marks the start of a turn and nothing more: its
// prompt text is dropped at ingest. Storing it as well would number the
// session's prompts twice, once by arrival and once by position in the
// transcript.
var promptsFromTranscript = map[string]bool{"claude-code": true, piAgentSlug: true}

// Devin's tool names are lowercase but carry the same tool_input shape as
// Claude Code's, so they map straight onto the canonical line-range tools.
var devinEditTools = map[string]string{
	"edit": "Edit", "write": "Write", "multiedit": "MultiEdit",
}

// SpoolAgentEvent is the synchronous hook path: capture the payload + cwd and
// hand them to the spool, then return. It deliberately does no DB or git work
// so the hook stays fast and can't pile up under tool-call bursts — the worker
// drains the spool and does the real ingest via ProcessAgentEnvelope.
func SpoolAgentEvent(agentSlug string) error {
	return SpoolAgentEventVia(agentSlug, "")
}

// SpoolAgentEventVia is SpoolAgentEvent for a hook whose command says which
// hook file it was written into (`posthook ingest --via`). Only the hook
// forwarded from Windows into WSL does: it can be installed in two files, and
// the worker tells one tool call delivered through both from two calls that
// look alike by that name.
func SpoolAgentEventVia(agentSlug, via string) error {
	raw, err := readStdin()
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	env := spool.Envelope{
		Agent:      agentSlug,
		Cwd:        cwd,
		ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Payload:    raw,
		Via:        via,
	}
	if runtime.GOOS == "linux" {
		env.WSLDistro = os.Getenv("WSL_DISTRO_NAME")
	}
	if answerSelfTest(env) {
		return nil
	}
	captureHook(env)
	return spool.Write(env)
}

// ProcessAgentEnvelope ingests one spooled agent event into the store. This is
// the heavy path (DB + git + transcript parsing) and runs in the background
// worker, not in the hook. cwd comes from the envelope (captured at fire time)
// because the worker runs in a different working directory.
func ProcessAgentEnvelope(env spool.Envelope) error {
	db, err := store.Open()
	if err != nil {
		return err
	}
	agentSlug := env.Agent
	raw := env.Payload
	if strings.TrimSpace(string(raw)) == "" {
		// Hook fired with no payload — usually a misconfigured agent or a
		// hook invoked outside its expected flow. Record it so `posthook
		// status` surfaces data-quality issues.
		if err := recordHookMisfire(db, agentSlug, env.Cwd); err != nil {
			return err
		}
		logx.Debugf("ingest --agent %s: no stdin payload, recorded misfire", agentSlug)
		return nil
	}

	// Some agents send non-JSON payloads or wrap them. Store raw text under
	// `raw` if parsing fails — beats dropping the event.
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		payload = map[string]any{"raw": string(raw)}
	}

	// Cursor also executes Claude Code-format hooks from ~/.claude/settings.json
	// alongside its native ~/.cursor/hooks.json, so the same Cursor event
	// arrives twice: once as --agent cursor and once as --agent claude-code.
	// The duplicate lands in a phantom "<agent>:<session>" session that both
	// mislabels the agent and skips the Cursor afterFileEdit dedup. Cursor
	// stamps every payload with cursor_version, so keep only the native
	// delivery. (store.deleteCursorCompatDuplicates repairs old rows.)
	if agentSlug != "cursor" && isCursorPayload(payload) {
		logx.Debugf("ingest --agent %s: dropping cursor-compat duplicate event", agentSlug)
		return nil
	}
	// Same story for GitHub Copilot, which runs Claude-format hooks from a
	// repository's .claude/settings.json: keep only the delivery from our own
	// ~/.copilot/hooks/posthook.json registration.
	if agentSlug != copilotAgentSlug && isCopilotPayload(payload) {
		logx.Debugf("ingest --agent %s: dropping copilot-compat duplicate event", agentSlug)
		return nil
	}
	// forwardedStored is run once an event forwarded from Windows is in the
	// database, so that its other delivery is recognised (wsl.go).
	var forwardedStored func()
	// Copilot's payload is stored in its normalized form: metrics, the
	// dashboard and the backfills read tool_name / tool_input straight from
	// events.payload and only know the canonical shapes (Edit/Write/MultiEdit
	// with new_string/content, apply_patch with lines_added). The original
	// tool name is kept under copilot_tool_name.
	if agentSlug == copilotAgentSlug {
		payload = normalizeCopilotPayload(payload)
		// Copilot in an editor on Windows, working in a project inside this
		// WSL distribution, names files the Windows way (wsl.go).
		if wslEnv, ok := wslEnvFor(env); ok && translateWindowsPaths(payload, wslEnv) {
			logx.Debugf("ingest --agent %s: translated Windows paths (cwd %v)", agentSlug, payload[windowsCwdKey])
			repeat, stored := forwardedRepeat(payload, env.ReceivedAt, env.Via)
			if repeat {
				logx.Debugf("ingest --agent %s: dropping the second delivery of a forwarded event", agentSlug)
				return nil
			}
			forwardedStored = stored
		}
		if normalized, err := json.Marshal(payload); err == nil {
			raw = normalized
		}
	}
	// Pi's payload likewise: its built-in edit/write/read/bash calls are stored
	// under the canonical names, with Pi's own under pi_tool_name (pi.go).
	if agentSlug == piAgentSlug {
		payload = normalizePiPayload(payload)
		if normalized, err := json.Marshal(payload); err == nil {
			raw = normalized
		}
	}

	id := uuid.NewString()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	rawEventType := pickString(payload, "hook_event_name", "event", "type")
	if rawEventType == "" {
		rawEventType = "unknown"
	}
	eventType := normalizeEventType(rawEventType)
	rawSessionID := pickString(payload, "session_id", "sessionId")
	sessionID := ""
	if rawSessionID != "" {
		sessionID = resolveSessionID(db, agentSlug, rawSessionID)
	}
	cwd := pickString(payload, "cwd")
	if cwd == "" {
		// Fall back to the cwd captured by the hook at fire time (env.Cwd),
		// not the worker's own cwd which is unrelated.
		cwd = env.Cwd
	}
	workspaceRoots := extractWorkspaceRoots(payload)
	applyPatchFiles := applyPatchFilesForPayload(payload)
	shellWrites := shellWritesForPayload(payload, eventType)
	filePath := extractFilePath(payload)
	if filePath == "" && len(applyPatchFiles) > 0 {
		filePath = applyPatchFiles[0].FilePath
	}
	if filePath == "" && len(shellWrites) > 0 {
		// A shell command that wrote a file is a file event too, so it shows
		// under the session's files touched even when no lines are located.
		filePath = shellWrites[0].FilePath
	}
	var resolvedFilePath, canonicalFilePath string
	if filePath != "" {
		resolvedFilePath = resolveEventFilePath(filePath, cwd, workspaceRoots)
		canonicalFilePath = gitx.Canonicalize(resolvedFilePath)
	}
	model := pickString(payload, "model", "model_id")

	patchLinesAdded := sql.NullInt64{}
	patchLinesRemoved := sql.NullInt64{}
	if len(applyPatchFiles) > 0 {
		a, r := 0, 0
		for _, f := range applyPatchFiles {
			a += f.LinesAdded
			r += f.LinesRemoved
		}
		patchLinesAdded = sql.NullInt64{Int64: int64(a), Valid: true}
		patchLinesRemoved = sql.NullInt64{Int64: int64(r), Valid: true}
	}

	repoRoot := findEventRepoRoot(cwd, canonicalFilePath, workspaceRoots)
	var repoID sql.NullString
	var relFilePath sql.NullString
	if repoRoot != "" {
		id, err := upsertRepositoryByCwd(db, repoRoot)
		if err != nil {
			return err
		}
		repoID = sql.NullString{String: id, Valid: true}
		// Where there is no git shadow (Windows), see to it that the
		// repository has the post-commit hook: this is the first posthook
		// hears of a repository cloned before it was installed.
		trackRepository(repoRoot)
		if canonicalFilePath != "" {
			if rel := gitx.RelPathInRepo(repoRoot, canonicalFilePath); rel != "" {
				relFilePath = sql.NullString{String: rel, Valid: true}
			}
		}
	}

	// Engineer identity: the confirmed identity in ~/.posthook/config.json wins
	// (set via `posthook identity --setup`); per-repo git config is the
	// fallback — it's often unset, or a personal address on side repos. A third
	// fallback (commit-author matching) runs later in backfill.
	engineerEmail := ""
	engineerName := ""
	if cfg, err := config.Load(); err == nil {
		engineerEmail = cfg.Engineer.Email
		engineerName = cfg.Engineer.Name
	}
	if repoRoot != "" {
		if engineerEmail == "" {
			engineerEmail = gitx.Run(repoRoot, "config", "--get", "user.email")
		}
		if engineerName == "" {
			engineerName = gitx.Run(repoRoot, "config", "--get", "user.name")
		}
	}

	if sessionID != "" {
		_, err := db.Exec(`
			INSERT INTO sessions (
				id, org_id, agent_slug, model_slug, repo_id, cwd, started_at,
				engineer_email, engineer_name
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				model_slug     = COALESCE(excluded.model_slug, sessions.model_slug),
				repo_id        = COALESCE(sessions.repo_id, excluded.repo_id),
				cwd            = COALESCE(sessions.cwd, excluded.cwd),
				engineer_email = COALESCE(sessions.engineer_email, excluded.engineer_email),
				engineer_name  = COALESCE(sessions.engineer_name, excluded.engineer_name),
				synced_at      = NULL`,
			sessionID, store.LocalOrgID, agentSlug, nullableString(model), repoID,
			cwd, ts, nullableString(engineerEmail), nullableString(engineerName))
		if err != nil {
			return err
		}
	}

	finalFilePath := canonicalFilePath
	if finalFilePath == "" {
		finalFilePath = resolvedFilePath
	}
	if finalFilePath == "" {
		finalFilePath = filePath
	}

	var sessIDArg sql.NullString
	if sessionID != "" {
		sessIDArg = sql.NullString{String: sessionID, Valid: true}
	}

	// What the event wrote, worked out before the row is inserted so the
	// counts go in with it (see capture.go). Read from the full in-memory
	// `payload`: the patch Claude Code reports lives in tool_response, which
	// TrimPayload drops below.
	//
	// firedAt is when the hook fired, as the hook itself recorded it. The
	// worker gets to the event later, so this is the only clock that says
	// which of the file's states the event could have seen (capture.go).
	firedAt, err := time.Parse(time.RFC3339Nano, env.ReceivedAt)
	firedKnown := err == nil
	if !firedKnown {
		firedAt = time.Now()
	}
	var capture *editCapture
	switch {
	case eventType == "PostToolUse" && len(applyPatchFiles) > 0:
		capture = captureApplyPatch(applyPatchFiles, cwd, workspaceRoots)
	case len(shellWrites) > 0:
		capture = captureShellWrites(db, shellWrites, cwd, workspaceRoots, firedAt)
	default:
		if toolName := lineRangeToolForEvent(agentSlug, eventType, payload); toolName != "" && canonicalFilePath != "" {
			capture = captureToolEdit(db, canonicalFilePath, toolName, payload, firedAt)
		}
	}
	if capture != nil {
		capture.score(db, sessionID)
	}

	// A prompt-submit event from an agent whose prompts are read from its
	// transcript is kept as a marker only: when a turn began. The prompt it
	// carries is not stored here, so registering the hook creates no second
	// place where prompt text lives (the transcript copy lands in
	// session_prompts at Stop, as it always has).
	if eventType == "UserPromptSubmit" && promptsFromTranscript[agentSlug] {
		if _, has := payload["prompt"]; has {
			delete(payload, "prompt")
			if without, err := json.Marshal(payload); err == nil {
				raw = without
			}
		}
	}

	// Store the trimmed payload: tool output (file contents, command output,
	// images) is dropped and oversized strings are capped. Everything the
	// prompt and transcript extraction below needs is read from the full
	// in-memory `payload`, not from the stored row.
	stored, droppedBytes := store.TrimPayload(raw)

	_, err = db.Exec(`
		INSERT INTO events (
			id, org_id, session_id, ts, event_type, agent_slug, cwd,
			file_path, repo_id, rel_file_path, lines_added, lines_removed, payload,
			lines_generated, lines_reworked, file_lines
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, store.LocalOrgID, sessIDArg, ts, eventType, agentSlug, cwd,
		nullableString(finalFilePath), repoID, relFilePath,
		patchLinesAdded, patchLinesRemoved, string(stored),
		capture.generatedArg(), capture.reworkedArg(), capture.fileLinesArg(db, finalFilePath, repoRoot, repoID))
	if err != nil {
		return err
	}
	if forwardedStored != nil {
		forwardedStored()
	}
	logx.Debugf("ingested %s event %s (session=%s, payload %d bytes, dropped %d)", agentSlug, eventType, sessionID, len(stored), droppedBytes)

	// Line ranges and capture state. Fail-soft: never block ingest on these.
	author := store.LineAuthor{EventID: id, SessionID: sessionID, Agent: agentSlug, TS: ts}
	lookRoots := []string{repoRoot}
	if cwd != "" {
		lookRoots = append(lookRoots, gitx.FindRepoRoot(cwd))
	}
	if capture != nil {
		writer := author
		if firedKnown && len(shellWrites) == 0 {
			// An edit tool's hook fires just after it has written. A shell
			// command's fires when the command ends, so when it wrote is
			// not known.
			writer.From = firedAt.Add(-hookDelay).UTC().Format(time.RFC3339Nano)
		}
		if err := capture.store(db, writer, firedAt); err != nil {
			logx.Warnf("line-range capture failed: %v", err)
		}
		// A commit made after this edit and before the worker got to it was
		// attributed without it. The edit was written a moment before its
		// hook fired, so that goes for a commit made in that moment too.
		edited := map[string]map[string]bool{}
		for i := range capture.files {
			fc := &capture.files[i]
			if !fc.countable || !fc.rel.Valid {
				continue
			}
			lookRoots = append(lookRoots, fc.root)
			if edited[fc.root] == nil {
				edited[fc.root] = map[string]bool{}
			}
			edited[fc.root][fc.rel.String] = true
		}
		for root, rels := range edited {
			reattributeRecentCommits(db, root, rels, firedAt.Add(-hookDelay))
		}
	}
	// Edits no payload describes are found by looking at the repository
	// once the worker has caught up (looks.go).
	queueLooks(db, eventType, agentSlug, payload, author, lookRoots, firedAt)

	// Cursor's beforeSubmitPrompt and Devin's UserPromptSubmit hooks carry the
	// typed prompt directly — neither exposes a readable transcript on Stop, so
	// this is the only moment the prompt is available.
	if (eventType == "beforeSubmitPrompt" || eventType == "UserPromptSubmit") && sessionID != "" && !promptsFromTranscript[agentSlug] {
		if promptText := pickString(payload, "prompt"); promptText != "" {
			if err := db.AppendHookPrompt(sessionID, agentSlug, ts, promptText); err != nil {
				logx.Warnf("prompt capture failed: %v", err)
			}
		}
	}

	// Stop event: parse the transcript (Claude JSONL, Codex rollout, Copilot
	// event stream or Pi session file — the hooks pass transcript_path, and
	// Copilot's is found by session id when they don't) to backfill model +
	// span + token totals.
	// Token totals are whole-transcript sums, so plain overwrite is idempotent
	// across repeated Stops in one session.
	if eventType == "Stop" && sessionID != "" {
		transcriptPath := pickString(payload, "transcript_path", "transcriptPath")
		if agentSlug == copilotAgentSlug {
			transcriptPath = copilotTranscriptPath(transcriptPath, rawSessionID)
		}
		if transcriptPath != "" {
			if summary := transcript.ParseFile(transcriptPath); summary != nil {
				tokens := tokenArgs(summary.Tokens)
				if _, err := db.Exec(`
					UPDATE sessions SET
						model_slug = COALESCE(?, model_slug),
						started_at = COALESCE(?, started_at),
						ended_at   = COALESCE(?, ended_at),
						input_tokens          = COALESCE(?, input_tokens),
						output_tokens         = COALESCE(?, output_tokens),
						cache_read_tokens     = COALESCE(?, cache_read_tokens),
						cache_creation_tokens = COALESCE(?, cache_creation_tokens),
						synced_at  = NULL
					WHERE id = ?`,
					nullableString(summary.Model),
					nullableString(summary.FirstTS),
					nullableString(summary.LastTS),
					tokens[0], tokens[1], tokens[2], tokens[3],
					sessionID); err != nil {
					logx.Warnf("transcript update failed: %v", err)
				} else {
					logx.Debugf("updated session %s from transcript: model=%s messages=%d",
						sessionID, summary.Model, summary.AssistantMessageCount)
				}
			}
			// The transcript is also the only place Claude Code / Codex /
			// Copilot expose the engineer's typed prompts. Extraction is idempotent per
			// (session, seq), so each Stop just appends the new tail.
			if prompts := transcript.ExtractUserPrompts(transcriptPath); len(prompts) > 0 {
				if n, err := db.UpsertSessionPrompts(sessionID, agentSlug, "transcript", prompts); err != nil {
					logx.Warnf("prompt capture failed: %v", err)
				} else if n > 0 {
					logx.Debugf("captured %d new prompts for session %s", n, sessionID)
				}
			}
		}
	}

	// A turn just ended: record any commit made in the repositories this
	// session worked in that posthook did not see being made (catchup.go).
	if eventType == "Stop" && sessionID != "" {
		catchUpSessionRepos(db, sessionID, repoRoot)
	}

	return nil
}

func recordHookMisfire(db *store.DB, agentSlug, cwd string) error {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	root := gitx.FindRepoRoot(cwd)
	var repoID sql.NullString
	if root != "" {
		id, err := upsertRepositoryByCwd(db, root)
		if err != nil {
			return err
		}
		repoID = sql.NullString{String: id, Valid: true}
	}
	_, err := db.Exec(`
		INSERT INTO events (
			id, org_id, session_id, ts, event_type, agent_slug, cwd,
			file_path, repo_id, rel_file_path, payload
		) VALUES (?, ?, NULL, ?, 'hook_misfire', ?, ?, NULL, ?, NULL, NULL)`,
		uuid.NewString(), store.LocalOrgID, time.Now().UTC().Format(time.RFC3339Nano),
		agentSlug, cwd, repoID)
	return err
}

// GitCommit records a single commit identified by repoRoot + sha. Called by
// the post-commit hook, the git shadow proxy, and the curl-pipe ingest.
func GitCommit(repoRoot, sha string) error {
	db, err := store.Open()
	if err != nil {
		return err
	}
	repoRoot = gitx.Canonicalize(repoRoot)

	const fmtStr = "%H%x1f%P%x1f%ae%x1f%an%x1f%cI%x1f%s"
	cmd := exec.Command("git", "log", "-1", "--format="+fmtStr, sha)
	cmd.Dir = repoRoot
	cmd.Env = gitx.BypassEnv()
	out, err := cmd.Output()
	if err != nil {
		logx.Warnf("git log failed for %s: %v", sha, err)
		return nil
	}
	line := strings.TrimSpace(string(out))
	parts := strings.SplitN(line, "\x1f", 6)
	for len(parts) < 6 {
		parts = append(parts, "")
	}
	parents := parts[1]
	email := parts[2]
	name := parts[3]
	committedAt := parts[4]
	subject := parts[5]

	parentSha := ""
	if parents != "" {
		parentSha = strings.Fields(parents)[0]
	}
	branch := gitx.Run(repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	remoteURL := gitx.Run(repoRoot, "config", "--get", "remote.origin.url")
	repoName := filepath.Base(repoRoot)
	if remoteURL != "" {
		repoName = guessRepoNameFromRemote(remoteURL)
	}
	repoID, err := upsertRepository(db, repoRoot, remoteURL, repoName)
	if err != nil {
		return err
	}

	// Per-file numstat for totals. A renamed file is one entry, under its
	// new name (gitx.CommitStats).
	stats, err := gitx.CommitStats(repoRoot, sha)
	if err != nil {
		logx.Warnf("git show --numstat failed for %s: %v", sha, err)
	}
	added, removed, filesChanged := 0, 0, 0
	type fileRow struct {
		path    string
		added   int
		removed int
	}
	var perFile []fileRow
	for _, f := range stats {
		added += f.Added
		removed += f.Removed
		filesChanged++
		perFile = append(perFile, fileRow{path: f.Path, added: f.Added, removed: f.Removed})
	}

	commitID := uuid.NewString()
	if committedAt == "" {
		committedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	// A commit is recorded once per repository, whichever of its checkouts
	// reports it. A rewrite is kept with the checkout of its original
	// (homeRepository); when it is reported again from the checkout it was
	// made in (the post-commit hook and the shadow both report a commit),
	// that record is the one to use, not a second one under this checkout.
	finalCommitID, recordedIn, known := recordedCommit(db, repoID, sha)
	if known {
		repoID = recordedIn
	} else {
		_, err = db.Exec(`
			INSERT INTO commits (
				id, org_id, repo_id, sha, parent_sha, author_email, author_name,
				committed_at, branch, message, lines_added, lines_removed, files_changed
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo_id, sha) DO NOTHING`,
			commitID, store.LocalOrgID, repoID, sha, nullableString(parentSha),
			nullableString(email), nullableString(name), committedAt,
			nullableString(branch), nullableString(subject),
			added, removed, filesChanged)
		if err != nil {
			logx.Warnf("commit insert failed: %v", err)
			return nil
		}
		if err := db.QueryRow(`SELECT id FROM commits WHERE repo_id = ? AND sha = ?`, repoID, sha).Scan(&finalCommitID); err != nil {
			finalCommitID = commitID
		}
	}

	for _, f := range perFile {
		if _, err := db.Exec(`
			INSERT INTO commit_files (commit_id, file_path, lines_added, lines_removed)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(commit_id, file_path) DO NOTHING`,
			finalCommitID, f.path, f.added, f.removed); err != nil {
			logx.Warnf("commit_files insert failed: %v", err)
		}
	}

	if len(sha) >= 7 {
		logx.Debugf("ingested commit %s in %s (+%d/-%d)", sha[:7], repoName, added, removed)
	}
	carried := carriedBy(db, repoRoot, repoID, sha, finalCommitID)
	repoID = homeRepository(db, repoID, finalCommitID, carried)
	// A commit recorded as it is made has no note of ours yet.
	attributeCarrying(db, repoRoot, repoID, sha, finalCommitID, carried, false)
	return nil
}

// homeRepository moves a commit to the repository row whose edits it carries
// and returns the row it is in afterwards.
//
// Every working tree is a repository row of its own, with its own edits. A
// rewrite made in another checkout (a worktree's branch amended or rebased
// from the main checkout, a commit cherry-picked from one worktree into
// another) has its edits where its original was recorded. Left under the
// checkout it was made in, it would be attributed against that checkout's
// edits and get nothing, and the merge request it lands in would count with
// 0 AI lines. carried is newest first; a commit that carries one of its own
// row's commits stays where it is. A commit that carries commits from
// several other rows goes with the newest, and its attribution reads the
// edits of the others as well (store.AttributionSources).
func homeRepository(db *store.DB, repoID, commitID string, carried []string) string {
	home := ""
	for _, carriedID := range carried {
		var row string
		if err := db.QueryRow(`SELECT repo_id FROM commits WHERE id = ?`, carriedID).Scan(&row); err != nil {
			continue
		}
		if row == repoID {
			return repoID
		}
		if home == "" {
			home = row
		}
	}
	if home == "" {
		return repoID
	}
	if _, err := db.Exec(`UPDATE commits SET repo_id = ?, synced_at = NULL WHERE id = ?`, home, commitID); err != nil {
		logx.Warnf("moving a commit to the checkout of its original failed: %v", err)
		return repoID
	}
	return home
}

// recordedCommit finds the record of a commit in the repository that repoID
// is a checkout of: under that row, else under another checkout of the same
// repository. A commit with the same SHA in an unrelated repository (a fork
// with its own remote) is not this repository's record.
func recordedCommit(db *store.DB, repoID, sha string) (commitID, recordedIn string, ok bool) {
	err := db.QueryRow(`
		SELECT id, repo_id FROM commits
		WHERE sha = ? AND repo_id IN `+store.CheckoutsOf+`
		ORDER BY (repo_id = ?) DESC LIMIT 1`, sha, repoID, repoID, repoID).Scan(&commitID, &recordedIn)
	return commitID, recordedIn, err == nil
}

// attributeAndNote (re)computes one recorded commit's attribution, retires
// the attribution of commits it has replaced, and writes its git note.
// hadNote says the commit already has a note from an earlier pass, which is
// removed when this pass leaves it nothing to say. repoRoot is the working
// tree to ask git in, repoID the row the commit is recorded under.
func attributeAndNote(db *store.DB, repoRoot, repoID, sha, commitID string, hadNote bool) {
	attributeCarrying(db, repoRoot, repoID, sha, commitID, carriedBy(db, repoRoot, repoID, sha, commitID), hadNote)
}

// attributeCarrying is attributeAndNote with the carried commits already
// worked out: they cost git calls, and all three steps need them.
func attributeCarrying(db *store.DB, repoRoot, repoID, sha, commitID string, carried []string, hadNote bool) {
	attributedSessions, err := db.RefreshCommitAttributionCarrying(commitID, repoRoot, carried)
	if err != nil {
		logx.Warnf("refresh attributions failed: %v", err)
	}
	if attributedSessions > 0 && len(sha) >= 7 {
		logx.Debugf("attributed commit %s to %d session(s)", sha[:7], attributedSessions)
	}
	retireCarried(db, repoRoot, sha, commitID, carried)
	if err := writeNoteForCommit(db, repoRoot, repoID, sha, commitID, carried, hadNote); err != nil {
		if len(sha) >= 7 {
			logx.Warnf("note write failed for %s: %v", sha[:7], err)
		}
	}
}

// noteEntry is one run of AI-written lines in a git note.
type noteEntry struct {
	Lines   string `json:"lines"`
	Agent   string `json:"agent"`
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
	TS      string `json:"ts"`
}

// noteV2 marks a note whose every line range is exact: the lines the commit
// is credited with, in the commit's own line numbers. A v1 note lists the
// ranges agent edits were recorded at before the commit, which are where the
// lines were when they were written. Both have the same shape, and a reader
// matches both the same way, by a line's number in the commit that
// introduced it; a v2 note is simply right where a v1 note can be off.
const (
	noteV1 = 1
	noteV2 = 2
)

// writeNoteForCommit writes the commit's git note from what it has just been
// attributed.
//
// A file whose attributed lines are on record (commit_ai_lines) is written
// from that record, one entry per run of consecutive lines. A file that was
// matched by position with no record is written, as before, from the line
// ranges of the edits in the commit's window.
func writeNoteForCommit(db *store.DB, repoRoot, repoID, sha, commitID string, carried []string, hadNote bool) error {
	var committedAt string
	if err := db.QueryRow(`SELECT committed_at FROM commits WHERE id = ?`, commitID).Scan(&committedAt); err != nil {
		return err
	}
	files := map[string][]noteEntry{}
	count := 0
	version := noteV2
	for _, r := range db.CommitLineRecords(commitID) {
		for _, run := range store.LineRuns(r.Numbers) {
			lines := strconv.Itoa(run[0])
			if run[1] != run[0] {
				lines += "-" + strconv.Itoa(run[1])
			}
			files[r.File] = append(files[r.File], noteEntry{Lines: lines, Agent: r.Agent, Session: r.SessionID, Model: r.Model, TS: r.TS})
			count++
		}
	}
	for file, entries := range files {
		sort.SliceStable(entries, func(i, j int) bool { return firstLine(entries[i].Lines) < firstLine(entries[j].Lines) })
		files[file] = entries
	}
	byPosition, err := positionMatchedFiles(db, commitID, files)
	if err != nil {
		return err
	}
	if len(byPosition) > 0 {
		ranged, n, err := rangeNoteEntries(db, repoID, commitID, committedAt, carried, byPosition)
		if err != nil {
			return err
		}
		if n > 0 {
			version = noteV1
			count += n
			for file, entries := range ranged {
				files[file] = entries
			}
		}
	}
	if count == 0 {
		if hadNote && derivedNote(repoRoot, sha) {
			// Not a note this machine wrote: `posthook notes carry` worked
			// it out from the notes of the commits this one holds, which
			// are someone else's sessions. Having nothing to say about the
			// commit here is no reason to take that away from everyone.
			return nil
		}
		if hadNote {
			// The note was written when this commit was attributed without an
			// earlier commit that has since been recorded. The ranges are
			// that commit's now, and a note left here would still claim them.
			if err := gitx.Exec(repoRoot, "notes", "--ref="+paths.NotesRef, "remove", "--ignore-missing", sha); err != nil {
				return err
			}
			if len(sha) >= 7 {
				logx.Debugf("note: no AI ranges left for %s, removed its note", sha[:7])
			}
			return nil
		}
		if len(sha) >= 7 {
			logx.Debugf("note: no AI ranges for %s, skipping", sha[:7])
		}
		return nil
	}

	note := struct {
		V      int                    `json:"v"`
		Commit string                 `json:"commit"`
		Files  map[string][]noteEntry `json:"files"`
	}{V: version, Commit: sha, Files: files}
	encoded, err := json.Marshal(note)
	if err != nil {
		return err
	}

	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "add", "-f", "-F", "-", sha)
	cmd.Dir = repoRoot
	cmd.Env = gitx.BypassEnv()
	cmd.Stdin = strings.NewReader(string(encoded))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git notes: %v: %s", err, string(out))
	}
	if len(sha) >= 7 {
		logx.Debugf("note: wrote %d range(s) for %s", count, sha[:7])
	}
	return nil
}

// derivedNote reports whether the commit's note is one that was derived from
// other commits' notes (it lists them under "carried") and not recorded.
func derivedNote(repoRoot, sha string) bool {
	body, err := gitx.Output(repoRoot, "notes", "--ref="+paths.NotesRef, "show", sha)
	if err != nil {
		return false
	}
	var note struct {
		Carried []string `json:"carried"`
	}
	return json.Unmarshal(body, &note) == nil && len(note.Carried) > 0
}

// firstLine is the first line of a note entry's "a-b" or "a".
func firstLine(lines string) int {
	first, _, _ := strings.Cut(lines, "-")
	n, _ := strconv.Atoi(first)
	return n
}

// positionMatchedFiles returns the files a commit is credited lines in that
// are not among recorded: those matched by position with no lines on record.
func positionMatchedFiles(db *store.DB, commitID string, recorded map[string][]noteEntry) (map[string]bool, error) {
	rows, err := db.Query(`
		SELECT DISTINCT file_path FROM commit_session_files
		WHERE commit_id = ? AND lines_attributed > 0`, commitID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, err
		}
		if _, ok := recorded[file]; !ok {
			out[file] = true
		}
	}
	return out, rows.Err()
}

// rangeNoteEntries returns the note entries of the named files from the line
// ranges of the edits in the commit's window, as every note was written
// before commit_ai_lines: the same edits attribution by position reads
// (store.AttributionSources), in the same window. A commit this one carries
// does not close it (store.CarriedCommits), and neither does one that gave
// the session's lines in the file up (store.ClosesWindow).
func rangeNoteEntries(db *store.DB, repoID, commitID, committedAt string, carried []string, only map[string]bool) (map[string][]noteEntry, int, error) {
	files := map[string][]noteEntry{}
	count := 0
	notCarried, carriedArgs := store.NotInClause("c2.id", carried)
	for _, src := range db.AttributionSources(repoID, committedAt, carried) {
		args := append([]any{commitID, src.RepoID, src.Until, src.Until}, carriedArgs...)
		args = append(args, commitID)
		rows, err := db.Query(`
			SELECT elr.rel_file_path, e.session_id, e.agent_slug, s.model_slug,
			       e.ts AS event_ts, elr.start_line, elr.end_line
			FROM commit_files cf
			JOIN event_line_ranges elr ON elr.rel_file_path = cf.file_path
			JOIN events e ON e.id = elr.event_id
			LEFT JOIN sessions s ON s.id = e.session_id
			WHERE cf.commit_id = ?
			  AND e.repo_id = ?
			  AND elr.rel_file_path IS NOT NULL
			  AND `+store.NamesLines+`
			  AND datetime(?) >= datetime(e.ts)
			  AND NOT EXISTS (
				SELECT 1
				FROM commits c2
				JOIN commit_files cf2 ON cf2.commit_id = c2.id
				WHERE c2.repo_id = e.repo_id
				  AND cf2.file_path = cf.file_path
				  AND datetime(c2.committed_at) >= datetime(e.ts)
				  AND datetime(c2.committed_at) < datetime(?)`+notCarried+`
				  AND `+store.ClosesWindow+`
			  )
			ORDER BY elr.rel_file_path, elr.start_line`,
			args...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var rel, agent, ts string
			var session, model sql.NullString
			var start, end int
			if err := rows.Scan(&rel, &session, &agent, &model, &ts, &start, &end); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if !only[rel] {
				continue
			}
			lineRange := fmt.Sprintf("%d", start)
			if start != end {
				lineRange = fmt.Sprintf("%d-%d", start, end)
			}
			files[rel] = append(files[rel], noteEntry{
				Lines:   lineRange,
				Agent:   agent,
				Session: session.String,
				Model:   model.String,
				TS:      ts,
			})
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	return files, count, nil
}

// ── helpers ───────────────────────────────────────────────────────────────

// hookDelay is how long before its hook fired an edit tool is taken to have
// written, at the earliest. The hook reports a write that has already
// happened, as a rule milliseconds before, and a commit can land in between
// (an auto-commit on save, the engineer in another terminal). An edit must
// not lose that commit because its hook fired in the next second.
const hookDelay = 3 * time.Second

// shellToolNames are the tool names under which agents run shell commands:
// Claude Code's Bash, Codex CLI's shell / exec_command, Cursor's Shell.
var shellToolNames = map[string]bool{
	"Bash": true, "bash": true, "shell": true, "Shell": true, "exec_command": true, "run_terminal_cmd": true,
}

// shellWritesForPayload returns the files a PostToolUse shell command wrote,
// parsed from its command text. Codex passes the command as an argv array
// (["bash", "-lc", "<script>"]); the script is the last element.
func shellWritesForPayload(payload map[string]any, eventType string) []lineranges.ShellWrite {
	if eventType != "PostToolUse" {
		return nil
	}
	toolName, _ := payload["tool_name"].(string)
	if !shellToolNames[toolName] {
		return nil
	}
	ti, ok := payload["tool_input"].(map[string]any)
	if !ok {
		return nil
	}
	command := ""
	switch v := ti["command"].(type) {
	case string:
		command = v
	case []any:
		if len(v) > 0 {
			command, _ = v[len(v)-1].(string)
		}
	}
	if strings.TrimSpace(command) == "" {
		return nil
	}
	return lineranges.ParseShellWrites(command)
}

func insertLineRanges(
	db *store.DB,
	eventID, filePath string,
	relFilePath sql.NullString,
	content []byte,
	toolName string,
	out lineranges.Extracted,
) error {
	if len(out.Ranges) == 0 {
		if out.Unlocated > 0 {
			logx.Debugf("line-range: %d edits unlocated in %s", out.Unlocated, filePath)
		}
		return nil
	}
	// blob_sha_after is the file as read while handling the event; NULL when
	// it was already gone and the ranges come from the payload alone.
	var shaHex sql.NullString
	if content != nil {
		sha := sha256.Sum256(content)
		shaHex = sql.NullString{String: hex.EncodeToString(sha[:]), Valid: true}
	}
	for _, r := range out.Ranges {
		if _, err := db.Exec(`
			INSERT INTO event_line_ranges (
				id, event_id, file_path, rel_file_path, blob_sha_after,
				start_line, end_line, new_text_lines
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), eventID, filePath, relFilePath, shaHex,
			r.StartLine, r.EndLine, r.NewTextLines); err != nil {
			return err
		}
	}
	target := filePath
	if relFilePath.Valid {
		target = relFilePath.String
	}
	if out.Unlocated > 0 {
		logx.Debugf("line-range: captured %d range(s) for %s on %s (%d unlocated)",
			len(out.Ranges), toolName, target, out.Unlocated)
	} else {
		logx.Debugf("line-range: captured %d range(s) for %s on %s",
			len(out.Ranges), toolName, target)
	}
	return nil
}

func upsertRepository(db *store.DB, rootPath, remoteURL, name string) (string, error) {
	var existing sql.NullString
	err := db.QueryRow(`SELECT id FROM repositories WHERE root_path = ?`, rootPath).Scan(&existing)
	if err == nil && existing.Valid {
		return existing.String, nil
	}
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	id := uuid.NewString()
	_, err = db.Exec(`
		INSERT INTO repositories (id, org_id, remote_url, name, root_path)
		VALUES (?, ?, ?, ?, ?)`,
		id, store.LocalOrgID, nullableString(remoteURL), name, rootPath)
	if err != nil {
		// Race: try one more read.
		var got sql.NullString
		if e2 := db.QueryRow(`SELECT id FROM repositories WHERE root_path = ?`, rootPath).Scan(&got); e2 == nil && got.Valid {
			return got.String, nil
		}
		return "", err
	}
	return id, nil
}

func upsertRepositoryByCwd(db *store.DB, rootPath string) (string, error) {
	remoteURL := gitx.Run(rootPath, "config", "--get", "remote.origin.url")
	name := filepath.Base(rootPath)
	if remoteURL != "" {
		name = guessRepoNameFromRemote(remoteURL)
	}
	return upsertRepository(db, rootPath, remoteURL, name)
}

func resolveSessionID(db *store.DB, agentSlug, rawSessionID string) string {
	var existing sql.NullString
	err := db.QueryRow(`SELECT agent_slug FROM sessions WHERE id = ?`, rawSessionID).Scan(&existing)
	if err == sql.ErrNoRows || !existing.Valid {
		return rawSessionID
	}
	if existing.String == agentSlug {
		return rawSessionID
	}
	return agentSlug + ":" + rawSessionID
}

func extractFilePath(payload map[string]any) string {
	if ti, ok := payload["tool_input"].(map[string]any); ok {
		if v, ok := ti["file_path"].(string); ok && v != "" {
			return v
		}
	}
	if fps, ok := payload["file_paths"].([]any); ok {
		for _, v := range fps {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	if v, ok := payload["file_path"].(string); ok && v != "" {
		return v
	}
	return ""
}

func extractWorkspaceRoots(payload map[string]any) []string {
	roots, _ := payload["workspace_roots"].([]any)
	var out []string
	for _, r := range roots {
		if s, ok := r.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func applyPatchFilesForPayload(payload map[string]any) []lineranges.ApplyPatchFile {
	if payload["tool_name"] != "apply_patch" {
		return nil
	}
	ti, ok := payload["tool_input"].(map[string]any)
	if !ok {
		return nil
	}
	cmd, _ := ti["command"].(string)
	if cmd == "" {
		return nil
	}
	return lineranges.ParseApplyPatch(cmd)
}

func resolveEventFilePath(filePath, cwd string, workspaceRoots []string) string {
	if filepath.IsAbs(filePath) {
		return filePath
	}
	// An absolute Windows path that reached a Linux build could not be
	// translated (ingest/wsl.go): it names a file in another distribution or
	// on a network share. It is not relative to anything here, so it is kept
	// as the agent wrote it rather than joined onto the working directory.
	if wslpath.IsWindowsPath(filePath) {
		return filePath
	}
	var bases []string
	if cwd != "" && gitx.FindRepoRoot(cwd) != "" {
		bases = append(bases, cwd)
		bases = append(bases, workspaceRoots...)
	} else {
		bases = append(bases, workspaceRoots...)
		if cwd != "" {
			bases = append(bases, cwd)
		}
	}
	if len(bases) == 0 {
		return filePath
	}
	// Prefer the first existing candidate; fall back to the first candidate.
	for _, base := range bases {
		candidate := filepath.Clean(filepath.Join(base, filePath))
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return filepath.Clean(filepath.Join(bases[0], filePath))
}

func findEventRepoRoot(cwd, canonicalFilePath string, workspaceRoots []string) string {
	if canonicalFilePath != "" {
		if r := gitx.FindRepoRoot(canonicalFilePath); r != "" {
			return r
		}
	}
	for _, root := range workspaceRoots {
		if r := gitx.FindRepoRoot(root); r != "" {
			return r
		}
	}
	if cwd != "" {
		return gitx.FindRepoRoot(cwd)
	}
	return ""
}

func lineRangeToolForEvent(agentSlug, eventType string, payload map[string]any) string {
	if eventType == "PostToolUse" {
		toolName, _ := payload["tool_name"].(string)
		if toolName == "" {
			return ""
		}
		if agentSlug == "cursor" && editTools[toolName] {
			// Cursor's afterFileEdit already captured ranges for these.
			return ""
		}
		if editTools[toolName] {
			return toolName
		}
		if canonical, ok := devinEditTools[strings.ToLower(toolName)]; ok && agentSlug == "devin" {
			return canonical
		}
		return ""
	}
	if eventType != "afterFileEdit" {
		return ""
	}
	if _, ok := payload["edits"].([]any); ok {
		return "MultiEdit"
	}
	if _, ok := payload["new_string"].(string); ok {
		return "Edit"
	}
	if _, ok := payload["content"].(string); ok {
		return "Write"
	}
	return ""
}

func lineRangeToolInput(payload map[string]any) *lineranges.ToolInput {
	// Prefer tool_input (Claude/Codex shape).
	if ti, ok := payload["tool_input"].(map[string]any); ok {
		out := lineranges.ToolInput{}
		if v, ok := ti["file_path"].(string); ok {
			out.FilePath = v
		}
		if v, ok := ti["old_string"].(string); ok {
			out.OldString = v
		}
		if v, ok := ti["new_string"].(string); ok {
			out.NewString = v
		}
		if v, ok := ti["content"].(string); ok {
			out.Content = v
		}
		if edits, ok := ti["edits"].([]any); ok {
			for _, e := range edits {
				em, ok := e.(map[string]any)
				if !ok {
					continue
				}
				oldStr, _ := em["old_string"].(string)
				newStr, _ := em["new_string"].(string)
				out.Edits = append(out.Edits, lineranges.Edit{OldString: oldStr, NewString: newStr})
			}
		}
		return &out
	}
	// Fall back to a flat synthesis (Cursor afterFileEdit shape).
	out := lineranges.ToolInput{}
	found := false
	if v, ok := payload["file_path"].(string); ok {
		out.FilePath = v
		found = true
	}
	if v, ok := payload["old_string"].(string); ok {
		out.OldString = v
		found = true
	}
	if v, ok := payload["new_string"].(string); ok {
		out.NewString = v
		found = true
	}
	if v, ok := payload["content"].(string); ok {
		out.Content = v
		found = true
	}
	if edits, ok := payload["edits"].([]any); ok {
		for _, e := range edits {
			em, ok := e.(map[string]any)
			if !ok {
				continue
			}
			oldStr, _ := em["old_string"].(string)
			newStr, _ := em["new_string"].(string)
			out.Edits = append(out.Edits, lineranges.Edit{OldString: oldStr, NewString: newStr})
		}
		if len(out.Edits) > 0 {
			found = true
		}
	}
	if !found {
		return nil
	}
	return &out
}

var remoteNameRE = regexp.MustCompile(`[\/:]([^/]+?)(\.git)?$`)

func guessRepoNameFromRemote(remote string) string {
	m := remoteNameRE.FindStringSubmatch(remote)
	if len(m) >= 2 {
		return m[1]
	}
	return remote
}

// isCursorPayload reports whether a hook payload originated from Cursor,
// regardless of which hook registration delivered it.
func isCursorPayload(payload map[string]any) bool {
	v, ok := payload["cursor_version"].(string)
	return ok && v != ""
}

func pickString(payload map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := payload[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// normalizeEventType folds the camelCase event names Cursor and GitHub
// Copilot use onto the PascalCase ones Claude Code (and Copilot's
// Claude-compatible aliases) deliver, so the rest of ingest keys on one
// spelling. Cursor-only events (afterFileEdit, beforeSubmitPrompt) pass
// through unchanged.
func normalizeEventType(et string) string {
	switch et {
	case "preToolUse":
		return "PreToolUse"
	case "postToolUse":
		return "PostToolUse"
	case "userPromptSubmitted", "userPromptSubmit":
		return "UserPromptSubmit"
	case "agentStop":
		return "Stop"
	case "sessionEnd":
		return "SessionEnd"
	case "sessionStart":
		return "SessionStart"
	}
	return et
}

// tokenArgs flattens an optional TokenUsage into four nullable SQL args
// (input, output, cache read, cache creation). All-NULL when the transcript
// carried no usage data, so COALESCE leaves existing values untouched.
func tokenArgs(t *transcript.TokenUsage) [4]sql.NullInt64 {
	var out [4]sql.NullInt64
	if t == nil {
		return out
	}
	for i, v := range []int64{t.Input, t.Output, t.CacheRead, t.CacheCreation} {
		out[i] = sql.NullInt64{Int64: v, Valid: true}
	}
	return out
}

func nullableString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func readStdin() ([]byte, error) {
	// If stdin is a TTY, treat as empty (matches the TS behavior — a
	// terminal-attached run is almost always a misfire).
	info, err := os.Stdin.Stat()
	if err == nil && (info.Mode()&os.ModeCharDevice) != 0 {
		return nil, nil
	}
	return io.ReadAll(os.Stdin)
}

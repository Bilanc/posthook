package ingest

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/bilanc/posthook/internal/spool"
	"github.com/bilanc/posthook/internal/wslpath"
)

// An editor on Windows can work in a project that lives in WSL. Its Copilot
// agent then runs on the Windows side: the hook is started there, forwarded
// into the distribution (installers/copilot_wsl.go), and its payload names
// every file the Windows way, as \\wsl.localhost\<distro>\home\me\app\a.php
// or C:\Users\me\AppData\…. The repository, git and the commits posthook
// matches edits against are all on the Linux side, so those paths are
// rewritten before anything reads them.

// windowsCwdKey keeps the working directory as the agent reported it, next to
// the translated cwd, so a stored event still shows it came across.
const windowsCwdKey = "windows_cwd"

// wslEnvFor is the WSL environment an envelope's paths are translated in. The
// hook records its distribution in the envelope because the worker, started
// from a service or long ago, may not carry WSL_DISTRO_NAME.
func wslEnvFor(env spool.Envelope) (wslpath.Env, bool) {
	if env.WSLDistro != "" {
		return wslpath.Env{Distro: env.WSLDistro, AutomountRoot: wslpath.AutomountRoot()}, true
	}
	return wslpath.Detect()
}

// payloadPathKeys are the top-level fields that hold one path.
var payloadPathKeys = []string{"cwd", "transcript_path", "transcriptPath", "file_path"}

// payloadPathListKeys are the top-level fields that hold a list of paths.
var payloadPathListKeys = []string{"workspace_roots", "file_paths"}

// toolInputPathKeys are the tool-argument fields that hold a file path, under
// the names the agents use and the one ingest normalizes them to.
var toolInputPathKeys = []string{"file_path", "filePath", "path"}

// patchPathPrefixes are the apply_patch lines that carry a path.
var patchPathPrefixes = []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "}

// translateWindowsPaths rewrites the Windows paths of a normalized hook
// payload, in place, to the paths the same files have inside the
// distribution. It reports whether anything changed. A payload with no
// Windows path in it, which is every payload from an agent running inside
// WSL, is left exactly as it was.
func translateWindowsPaths(payload map[string]any, env wslpath.Env) bool {
	ti, _ := payload["tool_input"].(map[string]any)

	// Whether the payload was written on Windows decides how a relative path
	// is read: there a backslash separates directories, on Linux it is an
	// ordinary character of a file name.
	fromWindows := false
	for _, k := range payloadPathKeys {
		if s, ok := payload[k].(string); ok && wslpath.IsWindowsPath(s) {
			fromWindows = true
		}
	}
	for _, k := range toolInputPathKeys {
		if s, ok := ti[k].(string); ok && wslpath.IsWindowsPath(s) {
			fromWindows = true
		}
	}

	changed := false
	fix := func(p string) string {
		if q, ok := env.ToLinux(p); ok {
			changed = true
			return q
		}
		if fromWindows && isRelativeWindowsPath(p) {
			changed = true
			return strings.ReplaceAll(p, `\`, "/")
		}
		return p
	}

	if cwd, ok := payload["cwd"].(string); ok {
		if fixed := fix(cwd); fixed != cwd {
			payload[windowsCwdKey] = cwd
		}
	}
	for _, k := range payloadPathKeys {
		if s, ok := payload[k].(string); ok {
			payload[k] = fix(s)
		}
	}
	for _, k := range payloadPathListKeys {
		list, ok := payload[k].([]any)
		if !ok {
			continue
		}
		for i, v := range list {
			if s, ok := v.(string); ok {
				list[i] = fix(s)
			}
		}
	}
	for _, k := range toolInputPathKeys {
		if s, ok := ti[k].(string); ok {
			ti[k] = fix(s)
		}
	}
	if payload["tool_name"] == "apply_patch" {
		if patch, ok := ti["command"].(string); ok {
			ti["command"] = mapPatchPaths(patch, fix)
		}
	}
	return changed
}

// isRelativeWindowsPath reports whether p reads as a relative path with
// Windows separators: src\Model\Helper.php.
func isRelativeWindowsPath(p string) bool {
	return p != "" && strings.Contains(p, `\`) && !strings.HasPrefix(p, "/") && !wslpath.IsWindowsPath(p)
}

// mapPatchPaths applies fix to the path on each file line of an apply_patch
// text and leaves every other line, the patch body included, untouched.
func mapPatchPaths(patch string, fix func(string) string) string {
	lines := strings.Split(patch, "\n")
	for i, line := range lines {
		// A patch written on Windows may end its lines with \r\n.
		body := strings.TrimSuffix(line, "\r")
		for _, prefix := range patchPathPrefixes {
			if strings.HasPrefix(body, prefix) {
				lines[i] = prefix + fix(strings.TrimPrefix(body, prefix)) + line[len(body):]
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

// forwardedRepeatWindow is how close together two deliveries of one event
// arrive. Each is a hook the editor runs for the same tool call, so they are
// apart by the time one hook takes to run.
const forwardedRepeatWindow = 5 * time.Second

// forwardedDelivery is one stored event that was forwarded from Windows: when
// its hook ran, and which hook file it came through.
type forwardedDelivery struct {
	at  time.Time
	via string
}

// forwardedSeen remembers the forwarded events of the last few seconds. The
// worker is one process that takes events in order, so memory is enough.
var forwardedSeen = struct {
	sync.Mutex
	by map[[sha256.Size]byte]forwardedDelivery
}{by: map[[sha256.Size]byte]forwardedDelivery{}}

// forwardedRepeat reports whether this event, forwarded from Windows, is a
// second delivery of one just stored. The forwarding hook can be installed in
// two places (the Windows user's hook directory and a repository's
// .github/hooks) because editors differ in which they read; one that reads
// both runs both for every tool call. The two payloads are the same event, so
// they are compared without their timestamp, which an editor may stamp per
// hook.
//
// Only a delivery through the other hook file counts. Each file's command
// says which it is (the envelope's Via), and two deliveries through the same
// file are two tool calls that happen to look alike, a file read twice, say,
// by an editor that sends no call id: both are kept. So is an envelope the
// spool hands over again after a failed write.
//
// When the event is not a repeat the caller runs stored once it is in the
// database. Remembering it any earlier would let a failed write, followed by
// the other file's delivery, leave neither of the two stored.
func forwardedRepeat(payload map[string]any, receivedAt, via string) (repeat bool, stored func()) {
	keyed := make(map[string]any, len(payload))
	for k, v := range payload {
		if k != "timestamp" {
			keyed[k] = v
		}
	}
	data, err := json.Marshal(keyed) // map keys are written in sorted order
	if err != nil {
		return false, func() {}
	}
	key := sha256.Sum256(data)
	at, err := time.Parse(time.RFC3339Nano, receivedAt)
	if err != nil {
		at = time.Now()
	}
	within := func(seen time.Time) bool {
		d := at.Sub(seen)
		return d <= forwardedRepeatWindow && d >= -forwardedRepeatWindow
	}

	forwardedSeen.Lock()
	defer forwardedSeen.Unlock()
	if seen, ok := forwardedSeen.by[key]; ok && seen.via != via && within(seen.at) {
		return true, nil
	}
	return false, func() {
		forwardedSeen.Lock()
		defer forwardedSeen.Unlock()
		if len(forwardedSeen.by) > 256 {
			for k, seen := range forwardedSeen.by {
				if !within(seen.at) {
					delete(forwardedSeen.by, k)
				}
			}
		}
		forwardedSeen.by[key] = forwardedDelivery{at: at, via: via}
	}
}

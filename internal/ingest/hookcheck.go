package ingest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"

	"github.com/bilanc/posthook/internal/atomicfs"
	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/spool"
)

// Two aids for finding out what an agent's hook really delivers, both off
// unless asked for. They live on the hook side because that is the only place
// the payload exists exactly as the agent sent it: the worker normalizes it
// before it is stored.

// SelfTestKey marks a payload sent by `posthook wsl-hooks --test`. It is not
// an agent event: the hook writes down what reached it and stops, so the
// command that sent it can compare, and nothing is spooled or stored.
const SelfTestKey = "posthook_selftest"

// selfTestMaxBytes bounds what a self-test may write. Its own payload is a
// few hundred bytes.
const selfTestMaxBytes = 64 << 10

var selfTestNonce = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// SelfTestReport is what the hook saw when a self-test payload reached it.
type SelfTestReport struct {
	Agent      string `json:"agent"`
	Cwd        string `json:"cwd"`
	WSLDistro  string `json:"wsl_distro"`
	ReceivedAt string `json:"received_at"`
	// Payload is the stdin the hook read, byte for byte.
	Payload []byte `json:"payload"`
}

// SelfTestDir is where self-test reports are left for their sender.
func SelfTestDir() string { return filepath.Join(paths.PosthookDir(), "selftest") }

// SelfTestReportPath is the report for one self-test.
func SelfTestReportPath(nonce string) string { return filepath.Join(SelfTestDir(), nonce+".json") }

// answerSelfTest handles a self-test payload and reports whether env was one.
func answerSelfTest(env spool.Envelope) bool {
	if len(env.Payload) > selfTestMaxBytes || !bytes.Contains(env.Payload, []byte(`"`+SelfTestKey+`"`)) {
		return false
	}
	var payload map[string]any
	if json.Unmarshal(env.Payload, &payload) != nil {
		return false
	}
	nonce, _ := payload[SelfTestKey].(string)
	if !selfTestNonce.MatchString(nonce) {
		return false
	}
	data, err := json.Marshal(SelfTestReport{
		Agent: env.Agent, Cwd: env.Cwd, WSLDistro: env.WSLDistro, ReceivedAt: env.ReceivedAt, Payload: env.Payload,
	})
	if err == nil {
		_ = atomicfs.Write(SelfTestReportPath(nonce), data, 0o600)
	}
	return true
}

// HookCaptureSwitchPath is the file whose presence turns hook capture on:
// `touch ~/.posthook/capture-hooks`, and delete it to stop.
func HookCaptureSwitchPath() string { return filepath.Join(paths.PosthookDir(), "capture-hooks") }

// HookCapturePath is where captured hook deliveries are appended, one JSON
// object a line.
func HookCapturePath() string { return filepath.Join(paths.PosthookDir(), "hook-capture.jsonl") }

// captureHook appends the delivery to HookCapturePath while the switch file
// exists. This is how an agent posthook has not been run against is read:
// its field names, tool names and path forms, before any normalizing. The
// file holds whatever the agent sent, code included, and stays on this
// machine.
func captureHook(env spool.Envelope) {
	if _, err := os.Stat(HookCaptureSwitchPath()); err != nil {
		return
	}
	line, err := json.Marshal(struct {
		ReceivedAt string `json:"received_at"`
		Agent      string `json:"agent"`
		Cwd        string `json:"cwd"`
		WSLDistro  string `json:"wsl_distro,omitempty"`
		Via        string `json:"via,omitempty"`
		Payload    string `json:"payload"`
	}{env.ReceivedAt, env.Agent, env.Cwd, env.WSLDistro, env.Via, string(env.Payload)})
	if err != nil {
		return
	}
	f, err := os.OpenFile(HookCapturePath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

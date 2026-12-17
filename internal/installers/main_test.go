package installers

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/testenv"
)

// These tests run git and edit the agents' settings under the home directory. testenv gives them a
// home of their own, out of reach of a posthook installed on this machine.
func TestMain(m *testing.M) {
	// The Pi extension tests need a posthook binary for the extension to
	// start. This test binary is that stand-in: see standIn.
	if mode := os.Getenv(standInEnv); mode != "" {
		os.Exit(actAsPosthook(mode))
	}
	os.Exit(testenv.Run(m.Run))
}

// standInEnv, when set, makes this test binary act as the posthook the Pi
// extension starts (`posthook ingest --agent pi`, with the event on standard
// input) instead of running the tests. Its value says how:
//
//	save:<dir>  write the event to a file of its own in dir
//	stuck       an ingest that never finishes: read nothing, stay up
//	slow        an ingest that takes a moment, then reads the event
//
// It is a program and not a shell script so that the same stand-in runs on
// Windows, where Node cannot start a #!/bin/sh file.
const standInEnv = "POSTHOOK_TEST_STAND_IN"

func actAsPosthook(mode string) int {
	switch {
	case strings.HasPrefix(mode, "save:"):
		event, err := io.ReadAll(os.Stdin)
		if err != nil {
			return 1
		}
		// A name of its own: process ids come round again quickly on Windows.
		file, err := os.CreateTemp(strings.TrimPrefix(mode, "save:"), "event-*.json")
		if err != nil {
			return 1
		}
		if _, err := file.Write(event); err != nil {
			return 1
		}
		if err := file.Close(); err != nil {
			return 1
		}
	case mode == "stuck":
		time.Sleep(30 * time.Second)
	case mode == "slow":
		time.Sleep(300 * time.Millisecond)
		_, _ = io.Copy(io.Discard, os.Stdin)
	default:
		return 2
	}
	return 0
}

// standIn returns the path of a stand-in posthook binary that behaves as mode
// says (see standInEnv), for the rest of the test.
func standIn(t *testing.T, mode string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(standInEnv, mode)
	return self
}

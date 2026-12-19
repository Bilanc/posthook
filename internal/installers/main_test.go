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
//	save:<dir>    write the event to a file of its own in dir
//	stuck:<file>  an ingest that never finishes: read nothing, and stay up
//	              for as long as file is there (half a minute at most)
//	slow          an ingest that takes a moment, then reads the event
//	args:<dir>    write the arguments it was started with to a file of its
//	              own in dir, one per line (the post-commit hook's stand-in)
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
	case strings.HasPrefix(mode, "stuck:"):
		// The file is in the test's temporary directory, so this process is
		// gone soon after the test is, and not still running when the test
		// binary it was started from is to be deleted.
		hold := strings.TrimPrefix(mode, "stuck:")
		for i := 0; i < 300; i++ {
			if _, err := os.Stat(hold); err != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	case mode == "slow":
		time.Sleep(300 * time.Millisecond)
		_, _ = io.Copy(io.Discard, os.Stdin)
	case strings.HasPrefix(mode, "args:"):
		file, err := os.CreateTemp(strings.TrimPrefix(mode, "args:"), "args-*.txt")
		if err != nil {
			return 1
		}
		if _, err := file.WriteString(strings.Join(os.Args[1:], "\n")); err != nil {
			return 1
		}
		if err := file.Close(); err != nil {
			return 1
		}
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

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// run runs a command to its end and returns what it wrote, to stdout and
// stderr together, and its exit code. The output goes through a file: a
// pipe stays open for as long as any program started along the way holds
// it, and the wait for that would look like the command hanging.
func run(t *testing.T, env []string, name string, args ...string) (string, int) {
	t.Helper()
	log, err := os.CreateTemp("", "posthook-install-test-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(log.Name())
	defer log.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdout = log
	cmd.Stderr = log
	err = cmd.Run()
	out, _ := os.ReadFile(log.Name())
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	default:
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		return "", -1
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

package installers

import (
	"os"
	"testing"

	"github.com/bilanc/posthook/internal/testenv"
)

// These tests run git and edit the agents' settings under the home directory. testenv gives them a
// home of their own, out of reach of a posthook installed on this machine.
func TestMain(m *testing.M) { os.Exit(testenv.Run(m.Run)) }

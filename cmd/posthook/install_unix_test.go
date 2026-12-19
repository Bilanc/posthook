//go:build !windows

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// install.sh and `posthook update`, which runs it again, against the sync
// mode a machine already has.
//
// An update hands its whole environment to the installer. A terminal that
// still has POSTHOOK_API_KEY and POSTHOOK_CLOUD_SYNC_MODE=full exported, from
// the team install line or a shell profile, used to make the installer write
// "full" over a machine that had been set to metadata_only, and the next
// batch went out with prompts and code in it. The installer may tighten a
// machine and never widens one.
//
// The installer runs for real, from the file in this repository, in a
// scratch home. The release it downloads is a build made here: a stand-in
// `curl`, first on PATH, serves it from a folder and fails for any address
// that is not the release or the installer, so nothing is fetched from the
// network. launchctl, systemctl and loginctl are stand-ins that fail, so the
// sync daemon of a posthook installed on this machine is not touched.
func TestUnixInstallerNeverWidensTheSyncMode(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	const version = "0.0.2"
	built := filepath.Join(t.TempDir(), "posthook")
	ldflags := "-X github.com/bilanc/posthook/internal/commands.version=" + version
	if out, err := exec.Command("go", "build", "-ldflags", ldflags, "-o", built, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	binary, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}

	// The release, as GoReleaser lays it out, and the installer beside it.
	dist := t.TempDir()
	archive := "posthook_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	archiveData := unixTarGz(t, map[string][]byte{"posthook": binary})
	sum := sha256.Sum256(archiveData)
	for name, data := range map[string][]byte{
		archive:         archiveData,
		"checksums.txt": []byte(hex.EncodeToString(sum[:]) + "  " + archive + "\n"),
		"install.sh":    script,
	} {
		if err := os.WriteFile(filepath.Join(dist, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	standIns := t.TempDir()
	curl := `#!/bin/sh
# Stand-in for curl in posthook's installer test: serves the release the test
# built, and nothing else.
url=""; out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
case "$url" in
  https://raw.githubusercontent.com/Bilanc/posthook/main/install.sh) src='` + dist + `/install.sh' ;;
  https://github.com/Bilanc/posthook/releases/download/v` + version + `/*) src='` + dist + `'/"${url##*/}" ;;
  *) echo "stand-in curl: not part of the test's release: $url" >&2; exit 22 ;;
esac
[ -f "$src" ] || exit 22
if [ -n "$out" ]; then cp "$src" "$out"; else cat "$src"; fi
`
	supervisorCalls := filepath.Join(standIns, "supervisor-calls.txt")
	supervisor := "#!/bin/sh\necho \"$0 $*\" >> '" + supervisorCalls + "'\nexit 1\n"
	for name, body := range map[string]string{"curl": curl, "launchctl": supervisor, "systemctl": supervisor, "loginctl": supervisor} {
		if err := os.WriteFile(filepath.Join(standIns, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// machine is a fresh home with nothing of posthook's in it, and the
	// environment that goes with it.
	type machine struct {
		home, bin string
		env       func(extra ...string) []string
	}
	newMachine := func(t *testing.T) machine {
		t.Helper()
		home := t.TempDir()
		installDir := filepath.Join(home, ".local", "bin")
		base := []string{
			"HOME=" + home,
			"PATH=" + standIns + string(os.PathListSeparator) + os.Getenv("PATH"),
			"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
			"POSTHOOK_INSTALL_DIR=" + installDir,
			"POSTHOOK_VERSION=" + version,
			"POSTHOOK_DASH_AUTOSTART=0",
			"POSTHOOK_BYPASS=1",
			"POSTHOOK_ENGINEER_EMAIL=dev@example.com",
			"TMPDIR=" + os.TempDir(),
		}
		return machine{home: home, bin: filepath.Join(installDir, "posthook"), env: func(extra ...string) []string {
			return append(append([]string(nil), base...), extra...)
		}}
	}
	team := []string{"POSTHOOK_API_KEY=test-key", "POSTHOOK_CLOUD_ENDPOINT=http://127.0.0.1:9/cloud"}
	syncMode := func(t *testing.T, m machine) string {
		t.Helper()
		out, code := run(t, m.env(), m.bin, "sync", "--status")
		if code != 0 {
			t.Fatalf("`posthook sync --status` exited with %d:\n%s", code, out)
		}
		config, _ := os.ReadFile(filepath.Join(m.home, ".posthook", "config.json"))
		switch {
		case strings.Contains(string(config), `"metadata_only"`):
			return "metadata_only"
		case strings.Contains(string(config), `"sync_mode": "full"`):
			return "full"
		}
		return "unset"
	}
	install := func(t *testing.T, m machine, extra ...string) (string, int) {
		t.Helper()
		return run(t, m.env(extra...), "sh", filepath.Join(dist, "install.sh"))
	}
	teamInstall := func(t *testing.T, m machine, mode string) {
		t.Helper()
		out, code := install(t, m, append(team, "POSTHOOK_CLOUD_SYNC_MODE="+mode)...)
		if code != 0 {
			t.Fatalf("the team install (sync mode %s) exited with %d:\n%s", mode, code, out)
		}
		if got, _ := run(t, m.env(), m.bin, "version"); !strings.Contains(got, "posthook "+version) {
			t.Fatalf("installed posthook reports %q, want version %s\ninstaller output:\n%s", got, version, out)
		}
	}

	t.Run("an update with full still exported keeps metadata_only", func(t *testing.T) {
		m := newMachine(t)
		teamInstall(t, m, "metadata_only")
		if got := syncMode(t, m); got != "metadata_only" {
			t.Fatalf("after a metadata_only team install the sync mode is %s", got)
		}
		// However the variable is spelled: it is read the way posthook reads
		// it, with spaces and capitals forgiven.
		// Only spaces is not a mode at all, and must not be written as the
		// default, full, either.
		for _, exported := range []string{"full", " Full ", "   "} {
			out, code := run(t, m.env(append(team, "POSTHOOK_CLOUD_SYNC_MODE="+exported)...), m.bin, "update", "--version", version)
			if code != 0 {
				t.Fatalf("`posthook update` with POSTHOOK_CLOUD_SYNC_MODE=%q exited with %d:\n%s", exported, code, out)
			}
			if got := syncMode(t, m); got != "metadata_only" {
				t.Fatalf("`posthook update` with POSTHOOK_CLOUD_SYNC_MODE=%q exported left the sync mode %s, was metadata_only\nupdate output:\n%s",
					exported, got, out)
			}
			if strings.TrimSpace(exported) != "" && !strings.Contains(out, "posthook sync --set-sync-mode full") {
				t.Errorf("the installer left the mode alone and did not say how to change it:\n%s", out)
			}
		}
		// The key and the endpoint still exported are written as before.
		config, _ := os.ReadFile(filepath.Join(m.home, ".posthook", "config.json"))
		for _, want := range []string{"test-key", "http://127.0.0.1:9/cloud"} {
			if !strings.Contains(string(config), want) {
				t.Errorf("config.json no longer holds %q:\n%s", want, config)
			}
		}
	})

	t.Run("the installer run again with full keeps metadata_only", func(t *testing.T) {
		m := newMachine(t)
		teamInstall(t, m, "metadata_only")
		teamInstall(t, m, "full")
		if got := syncMode(t, m); got != "metadata_only" {
			t.Fatalf("a second team install with POSTHOOK_CLOUD_SYNC_MODE=full left the sync mode %s, was metadata_only", got)
		}
		// Widening is what the engineer does on purpose, on the machine.
		if out, code := run(t, m.env(), m.bin, "sync", "--set-sync-mode", "full"); code != 0 {
			t.Fatalf("`posthook sync --set-sync-mode full` exited with %d:\n%s", code, out)
		}
		if got := syncMode(t, m); got != "full" {
			t.Fatalf("after `posthook sync --set-sync-mode full` the sync mode is %s", got)
		}
	})

	t.Run("metadata_only still tightens a machine that syncs in full", func(t *testing.T) {
		m := newMachine(t)
		teamInstall(t, m, "full")
		if got := syncMode(t, m); got == "metadata_only" {
			t.Fatalf("a team install with POSTHOOK_CLOUD_SYNC_MODE=full set the sync mode to metadata_only")
		}
		out, code := run(t, m.env(append(team, "POSTHOOK_CLOUD_SYNC_MODE=metadata_only")...), m.bin, "update", "--version", version)
		if code != 0 {
			t.Fatalf("`posthook update` exited with %d:\n%s", code, out)
		}
		if got := syncMode(t, m); got != "metadata_only" {
			t.Fatalf("an update with POSTHOOK_CLOUD_SYNC_MODE=metadata_only left the sync mode %s\nupdate output:\n%s", got, out)
		}
	})

	t.Run("a mode that is neither stops the installer before it changes anything", func(t *testing.T) {
		m := newMachine(t)
		out, code := install(t, m, append(team, "POSTHOOK_CLOUD_SYNC_MODE=metdata_only")...)
		if code == 0 {
			t.Fatalf("the installer accepted POSTHOOK_CLOUD_SYNC_MODE=metdata_only:\n%s", out)
		}
		if _, err := os.Stat(m.bin); !os.IsNotExist(err) {
			t.Errorf("the installer stopped on the sync mode and still installed the binary: %v", err)
		}
		if _, err := os.Stat(filepath.Join(m.home, ".posthook", "config.json")); !os.IsNotExist(err) {
			t.Errorf("the installer stopped on the sync mode and still wrote a config: %v", err)
		}
	})

	if calls, _ := os.ReadFile(supervisorCalls); !bytes.Contains(calls, []byte("posthook")) {
		// The stand-ins fail every call, and the installer carries on with a
		// warning. That they were reached shows it was the stand-ins a team
		// install asked for its daemon, not this machine's launchd or systemd.
		t.Errorf("a team install did not ask launchctl or systemctl for the sync daemon; calls recorded:\n%s", calls)
	}
}

// unixTarGz is a .tar.gz of files, each executable.
func unixTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

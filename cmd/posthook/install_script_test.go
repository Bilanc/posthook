package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// install.ps1 is fetched as text and run with `irm <url> | iex`, in whatever
// PowerShell the user has, and the team install link will put lines in front
// of it. That rules a few things out, which the file's own header lists.
// This checks them on every system, since only Windows can run the script
// (install_windows_test.go does).
func TestWindowsInstallerKeepsToItsRules(t *testing.T) {
	data, err := os.ReadFile("../../install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	var code []string // the lines that are not comments
	for i, line := range strings.Split(string(data), "\n") {
		for _, b := range []byte(line) {
			// Windows PowerShell reads a script without a byte order mark in
			// the machine's own code page, so anything but ASCII can arrive
			// as something else.
			if b < 0x20 || b > 0x7e {
				t.Errorf("line %d has a byte that is not printable ASCII (0x%02x): %q", i+1, b, line)
				break
			}
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			code = append(code, trimmed)
		}
	}
	if len(code) == 0 {
		t.Fatal("install.ps1 has no code")
	}

	// A param() block or a #Requires line only works at the very top of a
	// script, where the team link's lines will be.
	if strings.HasPrefix(strings.ToLower(code[0]), "param") {
		t.Errorf("install.ps1 starts with a param block: %q", code[0])
	}
	if regexp.MustCompile(`(?im)^\s*#requires\b`).Match(data) {
		t.Error("install.ps1 has a #Requires line")
	}

	forbidden := []struct{ pattern, why string }{
		{`(?i)(^|[\s;{(])exit\b`, "`exit` closes the PowerShell window the script was pasted into"},
		{`(?i)\bGet-FileHash\b`, "Get-FileHash is a script, which the Restricted execution policy does not load"},
		{`(?i)\bExpand-Archive\b`, "Expand-Archive is a script, which the Restricted execution policy does not load"},
		{`(?i)\$HOME\b`, "posthook keeps its data under USERPROFILE, which $HOME is not always"},
	}
	for _, f := range forbidden {
		re := regexp.MustCompile(f.pattern)
		for _, line := range code {
			if re.MatchString(line) {
				t.Errorf("%s: %q", f.why, line)
			}
		}
	}

	// What the script has to keep doing, each by the text that does it.
	required := []struct{ text, why string }{
		{`-notmatch '^posthook\.exe\.posthook-old-([0-9a-f]{8}|[0-9]+)$'`,
			"only a binary that posthook moved aside itself is deleted: oldBinaryMark and the names oldBinaryTag accepts in internal/commands/ownbinary.go"},
		{`$target + '.posthook-old-' +`,
			"a binary is moved aside under oldBinaryMark, the one name the cleanup looks for"},
		{`-notmatch '^https://'`,
			"release files are only fetched over https, or from this machine"},
	}
	for _, r := range required {
		found := false
		for _, line := range code {
			found = found || strings.Contains(line, r.text)
		}
		if !found {
			t.Errorf("install.ps1 no longer has %q: %s", r.text, r.why)
		}
	}
}

// The installer asks for a release file by a name the release build has to
// produce: posthook_<version>_windows_<arch>.zip.
func TestWindowsInstallerAsksForWhatTheReleaseBuilds(t *testing.T) {
	script, err := os.ReadFile("../../install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `"posthook_${ver}_windows_${arch}.zip"`) {
		t.Error("install.ps1 no longer asks for posthook_<version>_windows_<arch>.zip")
	}
	release, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config := string(release)
	for _, want := range []string{
		"      - windows\n", // a build target
		"      - goos: windows\n        formats:\n          - zip\n", // packed as a zip
		`name_template: "{{ .ProjectName }}_{{ .Version }}_{{ .Os }}_{{ .Arch }}"`,
	} {
		if !strings.Contains(config, want) {
			t.Errorf(".goreleaser.yaml no longer has:\n%s", want)
		}
	}
}

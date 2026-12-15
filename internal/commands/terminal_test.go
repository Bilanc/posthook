package commands

import (
	"bytes"
	"strings"
	"testing"
)

// promptRW is a terminal stand-in: the user's typing in, the prompt out.
type promptRW struct {
	in  *strings.Reader
	out bytes.Buffer
}

func (p *promptRW) Read(b []byte) (int, error)  { return p.in.Read(b) }
func (p *promptRW) Write(b []byte) (int, error) { return p.out.Write(b) }

// TestConfirmAcceptsOnlyYes covers the uninstall prompt's answers, including
// the CRLF a Windows console sends at the end of a line. It touches no files,
// so CI runs it on Windows too.
func TestConfirmAcceptsOnlyYes(t *testing.T) {
	cases := []struct {
		typed string
		want  bool
	}{
		{"y\n", true},
		{"yes\n", true},
		{"YES\n", true},
		{"y\r\n", true},
		{"  Yes  \r\n", true},
		{"n\n", false},
		{"no\r\n", false},
		{"\n", false},
		{"\r\n", false},
		{"", false}, // end of input, e.g. Ctrl-D or Ctrl-Z
		{"yep\n", false},
		{"maybe yes\n", false},
	}
	for _, c := range cases {
		rw := &promptRW{in: strings.NewReader(c.typed)}
		if got := confirm(rw, "Remove everything listed above? [y/N] "); got != c.want {
			t.Errorf("confirm with %q typed = %v, want %v", c.typed, got, c.want)
		}
		if got := rw.out.String(); got != "Remove everything listed above? [y/N] " {
			t.Errorf("prompt written = %q", got)
		}
	}
}

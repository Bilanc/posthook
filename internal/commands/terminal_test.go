package commands

import (
	"bytes"
	"io"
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

// consoleReads plays back a console read by read: each entry is what one
// Read returns, and an entry of "" is the end of input that Ctrl-D, or
// Ctrl-Z then Enter on Windows, produces. Reads after the script return EOF.
type consoleReads struct {
	reads []string
	out   bytes.Buffer
}

func (c *consoleReads) Read(b []byte) (int, error) {
	if len(c.reads) == 0 {
		return 0, io.EOF
	}
	next := c.reads[0]
	c.reads = c.reads[1:]
	if next == "" {
		return 0, io.EOF
	}
	return copy(b, next), nil
}

func (c *consoleReads) Write(b []byte) (int, error) { return c.out.Write(b) }

// TestPromptIdentityTreatsEndOfInputAsCancel: backing out of the identity
// prompt must save nothing, while a deliberate Enter still accepts the
// detected identity. It touches no files, so CI runs it on Windows too.
func TestPromptIdentityTreatsEndOfInputAsCancel(t *testing.T) {
	const detEmail, detName = "personal@example.com", "Sam"
	cases := []struct {
		name            string
		reads           []string
		wantEmail, want string
	}{
		{"Enter accepts the detected identity", []string{"\r\n", "\r\n"}, detEmail, detName},
		{"y and a typed name", []string{"y\n", "Sam Smith\n"}, detEmail, "Sam Smith"},
		{"a different email", []string{"sam@work.example\r\n", "\r\n"}, "sam@work.example", detName},
		{"n, then an email", []string{"n\n", "sam@work.example\n", "\n"}, "sam@work.example", detName},
		// Ctrl-Z then Enter on a Windows console: EOF first, the CRLF on the
		// next read. Neither question may take that CRLF as Enter.
		{"end of input at the email question", []string{"", "\r\n", "\r\n"}, "", ""},
		{"end of input after n", []string{"n\n", "", "\r\n"}, "", ""},
		{"end of input at the name question", []string{"\r\n", "", "\r\n"}, "", ""},
		{"an answer cut off by end of input", []string{"y", ""}, "", ""},
		{"no input at all", nil, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			email, name := promptIdentity(&consoleReads{reads: c.reads}, detEmail, detName)
			if email != c.wantEmail || name != c.want {
				t.Errorf("promptIdentity = (%q, %q), want (%q, %q)", email, name, c.wantEmail, c.want)
			}
		})
	}
}

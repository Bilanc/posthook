package wslpath

import (
	"bufio"
	"strings"
	"testing"
)

func TestToLinux(t *testing.T) {
	env := Env{Distro: "Ubuntu"}
	for _, tc := range []struct {
		name, in, want string
		ok             bool
	}{
		{"wsl.localhost with backslashes", `\\wsl.localhost\Ubuntu\home\me\app\src\a.php`, "/home/me/app/src/a.php", true},
		{"wsl$ with backslashes", `\\wsl$\Ubuntu\home\me\app`, "/home/me/app", true},
		{"forward slashes, as JetBrains writes them", "//wsl.localhost/Ubuntu/home/me/app", "/home/me/app", true},
		{"distribution name differs only in case", `\\WSL.LOCALHOST\ubuntu\home\me`, "/home/me", true},
		{"root of the distribution", `\\wsl.localhost\Ubuntu`, "/", true},
		{"root of the distribution with a slash", `\\wsl.localhost\Ubuntu\`, "/", true},
		{"a space in the path", `\\wsl.localhost\Ubuntu\home\me\my app\a b.php`, "/home/me/my app/a b.php", true},
		{"dot segments are resolved", `\\wsl.localhost\Ubuntu\home\me\app\..\lib\x.go`, "/home/me/lib/x.go", true},
		{"long-path UNC prefix", `\\?\UNC\wsl.localhost\Ubuntu\home\me`, "/home/me", true},
		{"file URL to the distribution", "file://wsl.localhost/Ubuntu/home/me/app/a.php", "/home/me/app/a.php", true},
		{"file URL with an escaped space", "file://wsl.localhost/Ubuntu/home/me/my%20app/a.php", "/home/me/my app/a.php", true},
		{"file URL with wsl$ escaped", "file://wsl%24/Ubuntu/home/me", "/home/me", true},

		{"drive path", `C:\Users\me\app\a.cs`, "/mnt/c/Users/me/app/a.cs", true},
		{"drive path, forward slashes", "D:/work/app", "/mnt/d/work/app", true},
		{"lower-case drive letter", `c:\Users\me`, "/mnt/c/Users/me", true},
		{"bare drive", "C:", "/mnt/c", true},
		{"drive root", `C:\`, "/mnt/c", true},
		{"long-path drive prefix", `\\?\C:\Users\me`, "/mnt/c/Users/me", true},
		{"file URL to a drive", "file:///C:/Users/me/app", "/mnt/c/Users/me/app", true},

		{"another distribution", `\\wsl.localhost\Debian\home\me`, `\\wsl.localhost\Debian\home\me`, false},
		{"a network share", `\\fileserver\share\x`, `\\fileserver\share\x`, false},
		{"no distribution named", `\\wsl.localhost\`, `\\wsl.localhost\`, false},
		{"drive-relative path", "C:app", "C:app", false},
		{"a Linux path", "/home/me/app", "/home/me/app", false},
		{"a relative path", `src\a.php`, `src\a.php`, false},
		{"an empty string", "", "", false},
		{"a URL that is not a file", "https://example.com/a", "https://example.com/a", false},
		{"a Linux file URL", "file:///home/me/app", "file:///home/me/app", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := env.ToLinux(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Errorf("ToLinux(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// With no distribution name to compare against (the worker lost the hook's
// environment), a path under any name is taken to be this distribution's:
// posthook only ever receives events forwarded into the one it runs in.
func TestToLinuxWithoutADistroNameAcceptsAnyName(t *testing.T) {
	got, ok := Env{}.ToLinux(`\\wsl.localhost\Ubuntu-22.04\home\me\app`)
	if got != "/home/me/app" || !ok {
		t.Errorf("got %q, %v", got, ok)
	}
}

func TestToLinuxHonoursTheAutomountRoot(t *testing.T) {
	for _, root := range []string{"/windir/", "/windir"} {
		got, ok := Env{AutomountRoot: root}.ToLinux(`C:\Users\me`)
		if got != "/windir/c/Users/me" || !ok {
			t.Errorf("root %q: got %q, %v", root, got, ok)
		}
	}
	// A root of "/" mounts the drives at /c, /d, …
	if got, _ := (Env{AutomountRoot: "/"}).ToLinux(`C:\Users\me`); got != "/c/Users/me" {
		t.Errorf("root /: got %q", got)
	}
}

func TestAutomountRootFromWSLConf(t *testing.T) {
	for _, tc := range []struct{ name, conf, want string }{
		{"no file content", "", "/mnt/"},
		{"default left alone", "[boot]\nsystemd=true\n", "/mnt/"},
		{"root set", "[automount]\nroot = /windir/\n", "/windir/"},
		{"root set without a trailing slash", "[automount]\nenabled = true\nroot=/win\n", "/win/"},
		{"quoted, with a comment and odd case", "# drives\n[AutoMount]\nRoot = \"/\"\n", "/"},
		{"a root key in another section is not it", "[network]\nroot = /nope/\n", "/mnt/"},
		{"a relative root is ignored", "[automount]\nroot = mnt\n", "/mnt/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := automountRootFrom(bufio.NewScanner(strings.NewReader(tc.conf))); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsWindowsPath(t *testing.T) {
	for in, want := range map[string]bool{
		`C:\Users\me`:                 true,
		"c:/Users/me":                 true,
		`\\wsl.localhost\Ubuntu\home`: true,
		"//wsl$/Ubuntu/home":          true,
		"/home/me":                    false,
		`src\a.php`:                   false,
		"C:app":                       false,
		"":                            false,
		"///weird":                    false,
	} {
		if got := IsWindowsPath(in); got != want {
			t.Errorf("IsWindowsPath(%q) = %v, want %v", in, got, want)
		}
	}
}

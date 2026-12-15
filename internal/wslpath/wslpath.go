// Package wslpath translates Windows paths into the paths the same files have
// inside a WSL distribution.
//
// An editor running on Windows can open a project that lives in WSL (JetBrains
// IDEs do, through \\wsl.localhost\<distro>\…). Its AI agent then runs on the
// Windows side and reports Windows paths, while posthook, git and the commits
// live inside the distribution. Everything posthook stores is a Linux path, so
// a hook payload that crossed over is translated on the way in.
//
// The translation is done here rather than by calling wslpath(1): it has to be
// the same on the machines the tests run on, and the worker that ingests events
// may not have the interop environment the hook had.
package wslpath

import (
	"bufio"
	"net/url"
	"os"
	"path"
	"runtime"
	"strings"
)

// DefaultAutomountRoot is where WSL mounts the Windows drives unless
// /etc/wsl.conf says otherwise.
const DefaultAutomountRoot = "/mnt/"

// Env is what a translation needs to know about the distribution posthook
// runs in.
type Env struct {
	// Distro is the distribution's name as Windows spells it in
	// \\wsl.localhost\<name>\…. Empty when it is not known; a path under any
	// distribution name is then taken to be this one's.
	Distro string
	// AutomountRoot is the directory the Windows drives are mounted under,
	// with a trailing slash. Empty means DefaultAutomountRoot.
	AutomountRoot string
}

// Detect reports whether this process runs inside WSL, and the environment to
// translate with if it does.
func Detect() (Env, bool) {
	if runtime.GOOS != "linux" {
		return Env{}, false
	}
	distro := os.Getenv("WSL_DISTRO_NAME")
	if distro == "" && !looksLikeWSL() {
		return Env{}, false
	}
	return Env{Distro: distro, AutomountRoot: AutomountRoot()}, true
}

// looksLikeWSL covers a process that lost WSL_DISTRO_NAME on the way (a
// systemd unit, a daemon started from one): the kernel still says so.
func looksLikeWSL() bool {
	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err == nil {
		return true
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		s := strings.ToLower(string(b))
		return strings.Contains(s, "microsoft") || strings.Contains(s, "wsl")
	}
	return false
}

// AutomountRoot reads the [automount] root from /etc/wsl.conf.
func AutomountRoot() string {
	f, err := os.Open("/etc/wsl.conf")
	if err != nil {
		return DefaultAutomountRoot
	}
	defer f.Close()
	return automountRootFrom(bufio.NewScanner(f))
}

func automountRootFrom(sc *bufio.Scanner) string {
	section := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "automount" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.ToLower(strings.TrimSpace(key)) != "root" {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if strings.HasPrefix(value, "/") {
			return withTrailingSlash(value)
		}
	}
	return DefaultAutomountRoot
}

func withTrailingSlash(s string) string {
	if strings.HasSuffix(s, "/") {
		return s
	}
	return s + "/"
}

func (e Env) automountRoot() string {
	if e.AutomountRoot == "" {
		return DefaultAutomountRoot
	}
	return withTrailingSlash(e.AutomountRoot)
}

// wslHosts are the names Windows serves a distribution's files under.
var wslHosts = []string{"wsl.localhost", "wsl$"}

// ToLinux translates a Windows path to the path of the same file inside the
// distribution. ok is false, and p is returned unchanged, when p is not a
// Windows path this distribution can reach:
//
//	\\wsl.localhost\Ubuntu\home\me\app  ->  /home/me/app
//	\\wsl$\Ubuntu\home\me\app           ->  /home/me/app
//	C:\Users\me\app                     ->  /mnt/c/Users/me/app
//
// Either slash is accepted, as are the \\?\ long-path prefix and file: URLs,
// since editors write all of them. A path under another distribution's name,
// a path on a network share and a drive-relative path (C:app) are left alone.
func (e Env) ToLinux(p string) (string, bool) {
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(strings.ToLower(s), "file:") {
		u, ok := fromFileURL(s)
		if !ok {
			return p, false
		}
		s = u
	}
	// \\?\C:\… and \\?\UNC\server\share\…
	if strings.HasPrefix(s, "//?/") {
		s = s[len("//?/"):]
		if len(s) >= 4 && strings.EqualFold(s[:4], "UNC/") {
			s = "//" + s[4:]
		}
	}

	if strings.HasPrefix(s, "//") {
		host, rest, _ := strings.Cut(s[2:], "/")
		if !isWSLHost(host) {
			return p, false
		}
		distro, inside, _ := strings.Cut(rest, "/")
		if distro == "" {
			return p, false
		}
		if e.Distro != "" && !strings.EqualFold(distro, e.Distro) {
			return p, false
		}
		return path.Clean("/" + inside), true
	}

	if len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':' && (len(s) == 2 || s[2] == '/') {
		drive := strings.ToLower(s[:1])
		return path.Clean(e.automountRoot() + drive + s[2:]), true
	}
	return p, false
}

// IsWindowsPath reports whether p is written the way Windows writes an
// absolute path: with a drive letter or as a UNC path.
func IsWindowsPath(p string) bool {
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(s, "//") && len(s) > 2 && s[2] != '/' {
		return true
	}
	return len(s) >= 3 && isDriveLetter(s[0]) && s[1] == ':' && s[2] == '/'
}

func isDriveLetter(c byte) bool {
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

func isWSLHost(host string) bool {
	for _, h := range wslHosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// fromFileURL turns file://wsl.localhost/Ubuntu/home/me and file:///C:/Users/me
// into //wsl.localhost/Ubuntu/home/me and C:/Users/me.
//
// The URL is taken apart by hand: net/url refuses the escaped "$" of
// file://wsl%24/… in a host name.
func fromFileURL(s string) (string, bool) {
	rest := s[len("file:"):]
	if !strings.HasPrefix(rest, "//") {
		return "", false
	}
	host, p, _ := strings.Cut(rest[2:], "/")
	host, errHost := url.PathUnescape(host)
	p, errPath := url.PathUnescape("/" + p)
	if errHost != nil || errPath != nil {
		return "", false
	}
	if host != "" && !strings.EqualFold(host, "localhost") {
		return "//" + host + p, true
	}
	// /C:/Users/me -> C:/Users/me
	if len(p) >= 3 && p[0] == '/' && isDriveLetter(p[1]) && p[2] == ':' {
		return p[1:], true
	}
	// file:////wsl.localhost/Ubuntu/… keeps the UNC slashes in the path.
	if strings.HasPrefix(p, "//") {
		return p, true
	}
	return "", false
}

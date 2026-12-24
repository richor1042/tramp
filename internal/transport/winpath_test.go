package transport

import (
	"testing"

	"github.com/marcfargas/tramp/internal/target"
)

func TestWindowsPaths(t *testing.T) {
	cases := []struct{ path, cwd, want, dir string }{
		{`C:\a\b.txt`, "D:/x", "C:/a/b.txt", "C:/a"},
		{"C:/a/b.txt", "D:/x", "C:/a/b.txt", "C:/a"},
		{"/C:/a/b.txt", "D:/x", "C:/a/b.txt", "C:/a"},
		{`c:\b.txt`, "", "c:/b.txt", "c:/"},
		{`src\中文 x.ts`, `D:\p\`, "D:/p/src/中文 x.ts", "D:/p/src"},
		{"a.ts", "D:/", "D:/a.ts", "D:/"},
		{"../b/a.ts", "D:/p", "D:/p/../b/a.ts", "D:/b"},
		{`\\nas\share\a`, "D:/p", "//nas/share/a", "/nas/share"},
	}
	for _, c := range cases {
		tr := &SSHTransport{cfg: target.TargetConfig{Cwd: c.cwd}, info: &RemoteInfo{Platform: "windows"}}
		got := tr.resolvePath(c.path)
		if got != c.want {
			t.Errorf("resolvePath(%q, cwd %q) = %q, want %q", c.path, c.cwd, got, c.want)
		}
		if d := tr.remoteDir(got); d != c.dir && c.path[0] != '\\' {
			t.Errorf("remoteDir(%q) = %q, want %q", got, d, c.dir)
		}
	}
	// A backslash is an ordinary character in names elsewhere.
	tr := &SSHTransport{cfg: target.TargetConfig{Cwd: "/w"}, info: &RemoteInfo{Platform: "linux"}}
	if got := tr.resolvePath(`a\b`); got != `/w/a\b` {
		t.Errorf("linux: %q", got)
	}
}

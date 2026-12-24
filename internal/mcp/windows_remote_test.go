package mcp

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/marcfargas/tramp/internal/target"
)

// Runs every remote tool against a real Windows OpenSSH server. The Windows
// workflow prepares one with examples/windows/setup.ps1.
func TestRealWindowsRemote(t *testing.T) {
	key, root := os.Getenv("TRAMP_TEST_WIN_KEY"), os.Getenv("TRAMP_TEST_WIN_ROOT")
	if key == "" || root == "" {
		t.Skip("TRAMP_TEST_WIN_KEY and TRAMP_TEST_WIN_ROOT not set")
	}
	svc := NewService(t.TempDir())
	ctx := context.Background()
	if err := svc.Manager.Add("win", target.TargetConfig{Type: "ssh", Host: "claudedev@127.0.0.1", Port: 22, IdentityFile: key, Shell: "pwsh", Cwd: root}); err != nil {
		t.Fatal(err)
	}
	svc.Manager.Switch("win")
	bash := func(cmd string) string {
		t.Helper()
		r, _, err := svc.RemoteBash(ctx, "", cmd, 60000)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		return strings.TrimSpace(r.Stdout) + r.Stderr
	}
	want := func(what, got, part string) {
		t.Helper()
		if !strings.Contains(got, part) {
			t.Errorf("%s: %q does not contain %q", what, got, part)
		}
	}
	want("whoami", bash("whoami"), "claudedev")
	want("cwd", strings.ReplaceAll(bash("(Get-Location).Path"), `\`, "/"), root)
	want("unicode and quotes", bash(`Write-Output "你好 it's ""q"""`), `你好 it's "q"`)

	const text = "one\nneedle 中文\nthree\n"
	back := strings.ReplaceAll(root, "/", `\`)
	for _, p := range []string{"src/it's 中文/a.ts", `src\b.ts`, root + "/abs/c.ts", back + `\abs\d.ts`} {
		for _, content := range []string{"first\n", text} { // create, then overwrite
			if err := svc.RemoteWrite(ctx, "", p, content); err != nil {
				t.Fatalf("write %q: %v", p, err)
			}
		}
		if got, err := svc.RemoteRead(ctx, "", p, 0, 0); err != nil || got != text {
			t.Errorf("read %q: %q, %v", p, got, err)
		}
		if err := svc.RemoteEdit(ctx, "", p, "three", "3", false); err != nil {
			t.Errorf("edit %q: %v", p, err)
		}
	}
	files := bash("(Get-ChildItem -Recurse -File -Force -Name) -join '|'")
	want("files", files, `src\it's 中文\a.ts`)
	if strings.Contains(files, ".tramp-") || strings.Count(files, "|") != 3 {
		t.Errorf("unexpected files: %q", files)
	}
	glob, err := svc.RemoteGlob(ctx, "", "*.ts", "")
	if err != nil {
		t.Error(err)
	}
	want("glob", glob, `abs\d.ts`)
	for mode, part := range map[string]string{"": "b.ts:2:needle 中文", "files_with_matches": "b.ts", "count": "b.ts:1"} {
		out, err := svc.RemoteGrep(ctx, "", "needle", "src", "", "*.ts", mode, 0)
		if err != nil {
			t.Error(err)
		}
		want("grep "+mode, out, part)
	}
	out, _ := svc.RemoteGrep(ctx, "", "needle", back+`\src\b.ts`, "", "", "", 1)
	want("grep context", strings.ReplaceAll(out, "\r", ""), "b.ts-3-3")
	ls, _ := svc.RemoteLS(ctx, "", "src")
	want("ls", ls, "b.ts")

	if r, _, err := svc.RemoteBash(ctx, "", "exit 3", 0); err != nil || r.ExitCode != 3 {
		t.Errorf("exit code: %+v %v", r, err)
	}
	// The account must not reach the owner's own files.
	if secret := os.Getenv("TRAMP_TEST_WIN_SECRET"); secret != "" {
		if got, err := svc.RemoteRead(ctx, "", secret, 0, 0); err == nil {
			t.Errorf("owner's file is readable: %q", got)
		}
	}
	bash("Remove-Item -Recurse src, abs")
}

//go:build !windows

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The generated commands are run in a real shell, so these tests check what
// they do and not how they are spelled.
func TestSearchArgumentsAreLiteral(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "it's my dir")
	os.Mkdir(sub, 0o755)
	os.WriteFile(filepath.Join(sub, "a.ts"), []byte("needle -x it's\n"), 0o644)
	marker := filepath.Join(dir, "INJECTED")
	evil := "x'; touch " + marker + "; echo '"

	mock := &mockTransportRemote{}
	svc := setupTestService(mock)
	ctx := context.Background()
	run := func() string {
		out, _ := exec.Command("/bin/sh", "-c", mock.lastCmd).CombinedOutput()
		return string(out)
	}

	svc.RemoteGlob(ctx, "", "*.ts", sub)
	if out := run(); !strings.Contains(out, "a.ts") {
		t.Errorf("glob: %q -> %q", mock.lastCmd, out)
	}
	for _, pattern := range []string{"needle", "-x", "it's"} {
		svc.RemoteGrep(ctx, "", pattern, sub, "", "*.ts", "", 0)
		if out := run(); !strings.Contains(out, "needle") {
			t.Errorf("grep %q: %q -> %q", pattern, mock.lastCmd, out)
		}
	}
	svc.RemoteLS(ctx, "", sub)
	if out := run(); !strings.Contains(out, "a.ts") {
		t.Errorf("ls: %q -> %q", mock.lastCmd, out)
	}

	svc.RemoteGlob(ctx, "", evil, dir)
	run()
	svc.RemoteGlob(ctx, "", "*", dir+"; touch "+marker)
	run()
	svc.RemoteGrep(ctx, "", evil, dir, "", evil, "", 0)
	run()
	svc.RemoteGrep(ctx, "", "x", "$(touch "+marker+")", "", "", "", 0)
	run()
	svc.RemoteLS(ctx, "", dir+"; touch "+marker)
	run()
	if _, err := os.Stat(marker); err == nil {
		t.Error("an argument was executed as a command")
	}

	svc.RemoteLS(ctx, "", "~/src")
	if !strings.Contains(mock.lastCmd, "/home/user/src") {
		t.Errorf("~ not expanded: %q", mock.lastCmd)
	}
	if _, err := svc.RemoteLS(ctx, "", "a\x00b"); err == nil {
		t.Error("null byte accepted")
	}
}

func TestRemoteEditRejectsAmbiguous(t *testing.T) {
	for _, old := range []string{"hello", ""} {
		mock := &mockTransportRemote{readResult: []byte("hello world, hello universe")}
		if err := setupTestService(mock).RemoteEdit(context.Background(), "", "/f", old, "x", false); err == nil {
			t.Errorf("old_string %q accepted", old)
		}
		if mock.writeResult != nil {
			t.Errorf("old_string %q: file was written", old)
		}
	}
}

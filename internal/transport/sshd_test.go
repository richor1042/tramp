//go:build !windows

package transport

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/marcfargas/tramp/internal/target"
)

// freezeProxy forwards TCP and can stop passing data without closing, like a
// tunnel whose other end went to sleep.
type freezeProxy struct {
	port   int
	frozen atomic.Bool
}

func newFreezeProxy(t *testing.T, to string) *freezeProxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	p := &freezeProxy{port: l.Addr().(*net.TCPAddr).Port}
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			for p.frozen.Load() {
				time.Sleep(20 * time.Millisecond)
			}
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				dst.Close()
				return
			}
		}
	}
	go func() {
		for {
			a, err := l.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", to)
			if err != nil {
				a.Close()
				continue
			}
			t.Cleanup(func() { a.Close(); b.Close() })
			go pipe(a, b)
			go pipe(b, a)
		}
	}()
	return p
}

// startSSHD runs a private sshd as the current user and points HOME at a
// temporary directory whose known_hosts lists only the server's ed25519 key.
func startSSHD(t *testing.T) (target.TargetConfig, *freezeProxy) {
	t.Helper()
	sshd := "/usr/sbin/sshd"
	if _, err := os.Stat(sshd); err != nil {
		t.Skip("sshd not installed")
	}
	dir := t.TempDir()
	for _, k := range []string{"host_ed25519:ed25519", "host_ecdsa:ecdsa", "client:ed25519"} {
		name, typ, _ := strings.Cut(k, ":")
		if out, err := exec.Command("ssh-keygen", "-q", "-N", "", "-t", typ, "-f", filepath.Join(dir, name)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	conf := fmt.Sprintf("ListenAddress 127.0.0.1:%d\nHostKey %s/host_ed25519\nHostKey %s/host_ecdsa\nAuthorizedKeysFile %s/client.pub\nStrictModes no\nUsePAM no\nPasswordAuthentication no\nPidFile none\nSubsystem sftp internal-sftp\n", port, dir, dir, dir)
	confPath := filepath.Join(dir, "sshd_config")
	os.WriteFile(confPath, []byte(conf), 0o600)
	var log bytes.Buffer
	cmd := exec.Command(sshd, "-D", "-e", "-f", confPath)
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sshd: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
			break
		}
		if i > 100 {
			t.Skipf("sshd did not start: %s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	proxy := newFreezeProxy(t, addr)
	pub, _ := os.ReadFile(filepath.Join(dir, "host_ed25519.pub"))
	os.Mkdir(filepath.Join(dir, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(dir, ".ssh", "known_hosts"), []byte(fmt.Sprintf("[127.0.0.1]:%d %s", proxy.port, pub)), 0o600)
	t.Setenv("HOME", dir)
	t.Setenv("SSH_AUTH_SOCK", "")
	u, _ := user.Current()
	return target.TargetConfig{
		Type: "ssh", Host: u.Username + "@127.0.0.1", Port: proxy.port,
		IdentityFile: filepath.Join(dir, "client"), Shell: "bash", Cwd: t.TempDir(),
	}, proxy
}

func connect(t *testing.T, cfg target.TargetConfig) *SSHTransport {
	t.Helper()
	tr := NewSSHTransport(cfg)
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func shorten(t *testing.T) {
	a, b, c := handshakeTimeout, keepaliveInterval, deadAfter
	handshakeTimeout, keepaliveInterval, deadAfter = time.Second, 200*time.Millisecond, time.Second
	t.Cleanup(func() { handshakeTimeout, keepaliveInterval, deadAfter = a, b, c })
}

func within(t *testing.T, d time.Duration, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s hung", what)
		return nil
	}
}

func TestSSHDExecAndHostKeys(t *testing.T) {
	cfg, _ := startSSHD(t) // also covers a server offering an unrecorded ecdsa key
	r, err := connect(t, cfg).Exec(context.Background(), "echo out; echo err >&2; exit 3", nil)
	if err != nil || r.Stdout != "out\n" || r.Stderr != "err\n" || r.ExitCode != 3 {
		t.Fatalf("got %+v, %v", r, err)
	}

	known := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
	other, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), "client.pub"))
	for name, content := range map[string]string{
		"changed": fmt.Sprintf("[127.0.0.1]:%d %s", cfg.Port, other),
		"unknown": "",
	} {
		os.WriteFile(known, []byte(content), 0o600)
		if err := NewSSHTransport(cfg).Connect(context.Background()); err == nil {
			t.Errorf("%s host key was accepted", name)
		}
	}
	os.Remove(known)
	if err := NewSSHTransport(cfg).Connect(context.Background()); err == nil {
		t.Error("connected without a known_hosts file")
	}
}

func TestSSHDWriteFile(t *testing.T) {
	cfg, _ := startSSHD(t)
	tr := connect(t, cfg)
	ctx := context.Background()
	big := bytes.Repeat([]byte("0123456789abcdef\n"), 200_000)

	real := filepath.Join(cfg.Cwd, "it's a $(touch pwned) file")
	os.WriteFile(real, []byte("old"), 0o640)
	link := filepath.Join(cfg.Cwd, "link")
	os.Symlink(real, link)
	before, _ := os.Stat(real)
	if err := tr.WriteFile(ctx, link, big); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(real)
	got, _ := os.ReadFile(real)
	if !bytes.Equal(got, big) {
		t.Error("content differs")
	}
	if after.Mode() != before.Mode() || after.Sys().(*syscall.Stat_t).Ino != before.Sys().(*syscall.Stat_t).Ino {
		t.Error("permissions or identity of the file changed")
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink was replaced")
	}

	if err := tr.WriteFile(ctx, "new dir/new.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(cfg.Cwd, "new dir/new.txt")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("new file: %v %v", fi, err)
	}
	if err := tr.WriteFile(ctx, cfg.Cwd, nil); err == nil {
		t.Error("wrote to a directory")
	}
	if m, _ := filepath.Glob(filepath.Join(cfg.Cwd, ".tramp-*")); len(m) != 0 {
		t.Errorf("temporary files left: %v", m)
	}
	if _, err := os.Stat(filepath.Join(cfg.Cwd, "pwned")); err == nil {
		t.Error("path was executed")
	}
}

func TestSSHDWriteInterrupted(t *testing.T) {
	shorten(t)
	cfg, proxy := startSSHD(t)
	tr := connect(t, cfg)
	path := filepath.Join(cfg.Cwd, "f")
	os.WriteFile(path, []byte("original"), 0o644)
	go func() {
		// Freeze once part of the upload has arrived.
		for {
			m, _ := filepath.Glob(filepath.Join(cfg.Cwd, ".tramp-*"))
			if len(m) > 0 {
				if fi, err := os.Stat(m[0]); err == nil && fi.Size() > 0 {
					proxy.frozen.Store(true)
					return
				}
			}
		}
	}()
	err := within(t, 10*time.Second, "write", func() error {
		return tr.WriteFile(context.Background(), path, make([]byte, 64<<20))
	})
	if err == nil {
		t.Fatal("interrupted write reported success")
	}
	if got, _ := os.ReadFile(path); string(got) != "original" {
		t.Errorf("original damaged: %d bytes", len(got))
	}
}

func TestSSHDDeadConnection(t *testing.T) {
	shorten(t)
	cfg, proxy := startSSHD(t)
	ctx := context.Background()

	tr := connect(t, cfg)
	go func() { time.Sleep(300 * time.Millisecond); proxy.frozen.Store(true) }()
	if err := within(t, 8*time.Second, "command", func() error {
		_, err := tr.Exec(ctx, "sleep 60", nil)
		return err
	}); err == nil {
		t.Error("command on a dead connection succeeded")
	}
	if err := within(t, 8*time.Second, "health check", func() error { return tr.HealthCheck(ctx) }); err == nil {
		t.Error("dead connection reported healthy")
	}
	within(t, 5*time.Second, "close", tr.Close)
	if err := within(t, 8*time.Second, "connect", func() error { return NewSSHTransport(cfg).Connect(ctx) }); err == nil {
		t.Error("connected through a frozen tunnel")
	}

	proxy.frozen.Store(false)
	r, err := connect(t, cfg).Exec(ctx, "sleep 2; echo ok", nil) // quiet but alive
	if err != nil || r.Stdout != "ok\n" {
		t.Errorf("after recovery: %+v %v", r, err)
	}
}

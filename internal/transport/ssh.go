// internal/transport/ssh.go
package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcfargas/tramp/internal/shell"
	"github.com/marcfargas/tramp/internal/target"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHTransport implements Transport over SSH using golang.org/x/crypto/ssh.
type SSHTransport struct {
	mu     sync.Mutex
	cfg    target.TargetConfig
	state  TransportState
	client *ssh.Client
	conn   *activityConn
	sftp   *sftp.Client
	info   *RemoteInfo
	driver shell.ShellDriver
}

// NewSSHTransport creates a new SSH transport for the given config.
func NewSSHTransport(cfg target.TargetConfig) *SSHTransport {
	return &SSHTransport{
		cfg:   cfg,
		state: StateDisconnected,
	}
}

func (t *SSHTransport) Type() TransportType   { return TransportSSH }
func (t *SSHTransport) State() TransportState { return t.state }
func (t *SSHTransport) Info() *RemoteInfo     { return t.info }

// Connect establishes the SSH connection, SFTP subsystem, and detects remote environment.
func (t *SSHTransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.state = StateConnecting

	user, host := parseSSHHost(t.cfg.Host)
	port := t.cfg.Port
	if port == 0 {
		port = 22
	}

	authMethods, err := buildAuthMethods(t.cfg.IdentityFile)
	if err != nil {
		t.state = StateError
		return fmt.Errorf("building auth methods: %w", err)
	}

	hostKeyCallback, err := buildHostKeyCallback(t.cfg.InsecureIgnoreHostKey)
	if err != nil {
		t.state = StateError
		return fmt.Errorf("host key verification: %w", err)
	}

	sshConfig := &ssh.ClientConfig{
		User:            user,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         time.Duration(t.cfg.Timeout) * time.Millisecond,
	}
	if sshConfig.Timeout == 0 {
		sshConfig.Timeout = 15 * time.Second
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	client, conn, err := dialSSH(ctx, addr, sshConfig, t.cfg.InsecureIgnoreHostKey)
	if err != nil {
		t.state = StateError
		return fmt.Errorf("SSH dial %s: %w", addr, err)
	}
	t.client = client
	t.conn = conn
	watch(client, conn)

	// Open SFTP subsystem
	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		client.Close()
		t.state = StateError
		return fmt.Errorf("SFTP subsystem: %w", err)
	}
	t.sftp = sftpClient

	// Select shell driver
	if t.cfg.Shell == "pwsh" {
		t.driver = shell.NewPwshDriver()
	} else {
		t.driver = shell.NewBashDriver()
	}

	// Detect remote environment
	info, err := t.detectRemoteInfo(ctx)
	if err != nil {
		sftpClient.Close()
		client.Close()
		t.state = StateError
		return fmt.Errorf("detecting remote info: %w", err)
	}
	t.info = info

	// Run session setup for PowerShell
	if t.cfg.Shell == "pwsh" {
		pwshDriver := t.driver.(*shell.PwshDriver)
		t.execSimple(ctx, pwshDriver.SessionSetup())
	}

	t.state = StateConnected
	return nil
}

// Close terminates the SSH connection.
func (t *SSHTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.state = StateDisconnected
	var errs []error
	if t.sftp != nil {
		if err := t.sftp.Close(); err != nil {
			errs = append(errs, err)
		}
		t.sftp = nil
	}
	if t.client != nil {
		if err := t.client.Close(); err != nil {
			errs = append(errs, err)
		}
		t.client = nil
	}
	if len(errs) > 0 {
		return fmt.Errorf("close errors: %v", errs)
	}
	return nil
}

// Exec executes a command on the remote host via a new SSH session channel.
func (t *SSHTransport) Exec(ctx context.Context, command string, opts *ExecOptions) (*ExecResult, error) {
	client, _, _ := t.handles()
	if client == nil {
		return nil, fmt.Errorf("not connected")
	}

	// Wrap with cwd if configured
	wrapped := t.driver.CwdWrap(command, t.cfg.Cwd)
	if t.isWindows() {
		wrapped = shell.WindowsPrelude + wrapped
	}

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("new session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	if opts != nil && opts.Stdin != nil {
		session.Stdin = opts.Stdin
	}

	// Handle timeout
	if opts != nil && opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(opts.Timeout)*time.Millisecond)
		defer cancel()
	}

	// Run with context cancellation
	done := make(chan error, 1)
	go func() {
		done <- session.Run(wrapped)
	}()

	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		return nil, fmt.Errorf("command timed out")
	case err := <-done:
		exitCode := 0
		if err != nil {
			if exitErr, ok := err.(*ssh.ExitError); ok {
				exitCode = exitErr.ExitStatus()
			} else {
				return nil, fmt.Errorf("exec error: %w", err)
			}
		}
		return &ExecResult{
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			ExitCode: exitCode,
		}, nil
	}
}

// ReadFile reads a file from the remote via SFTP.
func (t *SSHTransport) ReadFile(ctx context.Context, path string) ([]byte, error) {
	_, sftpClient, _ := t.handles()
	if sftpClient == nil {
		return nil, fmt.Errorf("not connected")
	}

	resolved := t.resolvePath(path)
	f, err := sftpClient.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", resolved, err)
	}
	defer f.Close()

	return io.ReadAll(f)
}

// WriteFile writes a file on the remote. The content is uploaded in full to a
// temporary file next to the destination and only then copied over it on the
// remote side, so losing the connection mid-upload leaves the original intact.
// Copying (not renaming) keeps the owner, permissions, ACLs and symlinks.
func (t *SSHTransport) WriteFile(ctx context.Context, path string, content []byte) error {
	client, sftpClient, _ := t.handles()
	if client == nil || sftpClient == nil {
		return fmt.Errorf("not connected")
	}

	resolved := t.resolvePath(path)
	if strings.ContainsRune(resolved, 0) {
		return fmt.Errorf("path contains a null byte")
	}
	info, statErr := sftpClient.Stat(resolved)
	if statErr == nil && info.IsDir() {
		return fmt.Errorf("%s is a directory", resolved)
	}

	// Ensure parent directory exists
	dir := t.remoteDir(resolved)
	if err := sftpClient.MkdirAll(dir); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s/.tramp-%x.tmp", filepath.ToSlash(dir), suffix)
	if err := uploadTemp(sftpClient, tmp, content, statErr == nil && !t.isWindows()); err != nil {
		sftpClient.Remove(tmp)
		return fmt.Errorf("uploading %s (original not modified): %w", resolved, err)
	}

	var cmd string
	if t.cfg.Shell == "pwsh" {
		quoted := shell.NewPwshDriver() // method arguments must always be quoted
		cmd = fmt.Sprintf("$ErrorActionPreference = 'Stop'; [IO.File]::Copy(%s, %s, $true)",
			quoted.ForceQuote(tmp), quoted.ForceQuote(resolved))
		if t.isWindows() {
			cmd = shell.WindowsPrelude + cmd
		}
	} else {
		cmd = fmt.Sprintf("cp -- %s %s", t.driver.Escape(tmp), t.driver.Escape(resolved))
	}
	if err := runCopy(ctx, client, cmd); err != nil {
		// The copy may have started, so keep the complete upload for recovery.
		return fmt.Errorf("replacing %s: %w (the full new content is kept in %s)", resolved, err, tmp)
	}
	if err := sftpClient.Remove(tmp); err != nil {
		return fmt.Errorf("%s was written, but removing %s failed: %w", resolved, tmp, err)
	}
	return nil
}

// uploadTemp creates a new file and writes content to it. When it will replace
// an existing file it is made private, as the original may be; the copy keeps
// the original's permissions. A new file gets its permissions from this one.
func uploadTemp(c *sftp.Client, tmp string, content []byte, private bool) error {
	f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	if private {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return err
		}
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// runCopy runs a command and reports its stderr on failure.
func runCopy(ctx context.Context, client *ssh.Client, cmd string) error {
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	var stderr bytes.Buffer
	session.Stderr = &stderr
	done := make(chan error, 1)
	go func() { done <- session.Run(cmd) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
}

// handles returns the live connection objects, or nils when not connected.
func (t *SSHTransport) handles() (*ssh.Client, *sftp.Client, *activityConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != StateConnected {
		return nil, nil, nil
	}
	return t.client, t.sftp, t.conn
}

// HealthCheck verifies the connection is still alive.
func (t *SSHTransport) HealthCheck(ctx context.Context) error {
	client, _, conn := t.handles()
	if client == nil {
		return fmt.Errorf("not connected")
	}
	if err := probe(ctx, client, conn); err != nil {
		if errors.Is(err, errConnDead) {
			client.Close() // so that Close does not block on the dead connection
		}
		return fmt.Errorf("health check failed: %w", err)
	}
	return nil
}

// detectRemoteInfo probes the remote for shell, platform, arch, and homedir.
func (t *SSHTransport) detectRemoteInfo(ctx context.Context) (*RemoteInfo, error) {
	info := &RemoteInfo{}

	// Shell is configured, not detected for SSH
	info.Shell = t.cfg.Shell
	if info.Shell == "" {
		info.Shell = "bash"
	}

	if info.Shell == "pwsh" {
		// PowerShell detection
		if out, err := t.execSimple(ctx, PwshPlatformCommand()); err == nil {
			info.Platform = strings.TrimSpace(out)
		}
		if out, err := t.execSimple(ctx, PwshArchCommand()); err == nil {
			info.Arch = ParsePwshArch(out)
		}
		if out, err := t.execSimple(ctx, "(Get-Location).Path"); err == nil {
			info.Homedir = strings.TrimSpace(out)
		}
	} else {
		// Bash/POSIX detection
		if out, err := t.execSimple(ctx, "uname -s"); err == nil {
			info.Platform = ParsePlatform(out)
		}
		if out, err := t.execSimple(ctx, "uname -m"); err == nil {
			info.Arch = ParseArch(out)
		}
		if out, err := t.execSimple(ctx, "echo $HOME"); err == nil {
			info.Homedir = strings.TrimSpace(StripAnsi(out))
		}
	}

	return info, nil
}

// execSimple runs a command and returns stdout. Used during setup probes.
func (t *SSHTransport) execSimple(_ context.Context, command string) (string, error) {
	session, err := t.client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()

	var stdout bytes.Buffer
	session.Stdout = &stdout
	err = session.Run(command)
	return stdout.String(), err
}

// resolvePath resolves a path relative to the configured cwd.
func (t *SSHTransport) resolvePath(path string) string {
	if t.isWindows() {
		return resolveWindowsPath(path, t.cfg.Cwd)
	}
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return path
	}
	if t.cfg.Cwd != "" {
		return t.cfg.Cwd + "/" + path
	}
	return path
}

func (t *SSHTransport) isWindows() bool {
	return t.info != nil && t.info.Platform == "windows"
}

// remoteDir returns the parent directory of an already resolved path.
func (t *SSHTransport) remoteDir(resolved string) string {
	if !t.isWindows() {
		return filepath.Dir(resolved)
	}
	dir := pathpkg.Dir(resolved)
	if strings.HasSuffix(dir, ":") {
		dir += "/" // "C:" alone means the current directory of that drive
	}
	return dir
}

var windowsDrive = regexp.MustCompile(`^/?([A-Za-z]:)(/|$)`)

// resolveWindowsPath resolves a path for a Windows remote, whatever system
// tramp itself runs on. The result uses forward slashes, which both SFTP and
// PowerShell accept.
func resolveWindowsPath(path, cwd string) string {
	path = strings.ReplaceAll(path, `\`, "/")
	if m := windowsDrive.FindStringSubmatch(path); m != nil {
		path = strings.TrimPrefix(path, "/")
		if m[2] == "" {
			path += "/"
		}
		return path
	}
	if strings.HasPrefix(path, "/") || cwd == "" {
		return path
	}
	return strings.TrimSuffix(resolveWindowsPath(cwd, ""), "/") + "/" + path
}

// parseSSHHost splits "user@host" into user and host parts.
func parseSSHHost(hostStr string) (user, host string) {
	if u, h, ok := strings.Cut(hostStr, "@"); ok {
		return u, h
	}
	return "", hostStr
}

// buildHostKeyCallback returns a host key callback.
// If insecure is true, accepts any host key.
// Otherwise, checks ~/.ssh/known_hosts.
func buildHostKeyCallback(insecure bool) (ssh.HostKeyCallback, error) {
	if insecure {
		return ssh.InsecureIgnoreHostKey(), nil
	}

	knownHostsPath := filepath.Join(expandHome("~/.ssh"), "known_hosts")
	if _, err := os.Stat(knownHostsPath); err != nil {
		return nil, fmt.Errorf("cannot verify the host key: %w; connect once with ssh and confirm the fingerprint to create the file", err)
	}

	callback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", knownHostsPath, err)
	}
	return callback, nil
}

// dialSSH connects with a deadline on the whole handshake. A tunnel endpoint
// can accept TCP while the machine behind it is asleep and never answers.
func dialSSH(ctx context.Context, addr string, cfg *ssh.ClientConfig, insecure bool) (*ssh.Client, *activityConn, error) {
	dialer := net.Dialer{Timeout: cfg.Timeout}
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	if !insecure {
		cfg.HostKeyAlgorithms = knownHostKeyAlgorithms(cfg.HostKeyCallback, addr, raw.RemoteAddr())
	}

	conn := newActivityConn(raw)
	raw.SetDeadline(time.Now().Add(handshakeTimeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		raw.Close()
		return nil, nil, err
	}
	raw.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), conn, nil
}

// knownHostKeyAlgorithms returns the algorithms matching the keys recorded for
// addr. Without this the server may offer a key type that is not recorded, and
// a trusted host would be rejected as a mismatch. It returns nil (library
// defaults) for unknown hosts, which the callback then rejects.
func knownHostKeyAlgorithms(cb ssh.HostKeyCallback, addr string, remote net.Addr) []string {
	var keyErr *knownhosts.KeyError
	if !errors.As(cb(addr, remote, probeKey{}), &keyErr) {
		return nil
	}
	var algos []string
	for _, known := range keyErr.Want {
		if known.Key.Type() == ssh.KeyAlgoRSA {
			algos = append(algos, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			algos = append(algos, known.Key.Type())
		}
	}
	return algos
}

// probeKey never matches a recorded key; it makes the callback list them.
type probeKey struct{}

func (probeKey) Type() string                        { return "tramp-probe" }
func (probeKey) Marshal() []byte                     { return []byte("tramp-probe") }
func (probeKey) Verify([]byte, *ssh.Signature) error { return errors.New("probe key") }

// buildAuthMethods creates SSH auth methods from available sources.
func buildAuthMethods(identityFile string) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod
	var tried []string

	// 1. Try SSH agent
	if agentConn := sshAgentConn(); agentConn != nil {
		methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(agentConn).Signers))
		tried = append(tried, "agent: connected")
	} else {
		tried = append(tried, "agent: not available")
	}

	// 2. Try identity file
	if identityFile != "" {
		expanded := expandHome(identityFile)
		key, err := os.ReadFile(expanded)
		if err != nil {
			tried = append(tried, fmt.Sprintf("key %s: %v", expanded, err))
		} else {
			signer, err := ssh.ParsePrivateKey(key)
			if err != nil {
				tried = append(tried, fmt.Sprintf("key %s: parse error: %v", expanded, err))
			} else {
				methods = append(methods, ssh.PublicKeys(signer))
				tried = append(tried, fmt.Sprintf("key %s: loaded", expanded))
			}
		}
	}

	// 3. Try default key locations
	for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
		path := filepath.Join(expandHome("~/.ssh"), name)
		key, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			tried = append(tried, fmt.Sprintf("key %s: parse error: %v", path, err))
			continue
		}
		methods = append(methods, ssh.PublicKeys(signer))
		tried = append(tried, fmt.Sprintf("key %s: loaded", path))
	}

	if len(methods) == 0 {
		return nil, fmt.Errorf("no SSH auth methods available (tried: %s)", strings.Join(tried, "; "))
	}
	return methods, nil
}

// ForwardPort creates a local TCP listener that forwards to a remote address via SSH.
// Returns the listener (caller must close it) and starts forwarding in the background.
func (t *SSHTransport) ForwardPort(localAddr, remoteAddr string) (net.Listener, error) {
	if t.client == nil {
		return nil, fmt.Errorf("not connected")
	}

	listener, err := net.Listen("tcp", localAddr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", localAddr, err)
	}

	go func() {
		for {
			local, err := listener.Accept()
			if err != nil {
				return // listener closed
			}
			go func(local net.Conn) {
				remote, err := t.client.Dial("tcp", remoteAddr)
				if err != nil {
					local.Close()
					return
				}
				go func() {
					defer remote.Close()
					io.Copy(remote, local)
				}()
				go func() {
					defer local.Close()
					io.Copy(local, remote)
				}()
			}(local)
		}
	}()

	return listener, nil
}

// sshAgentConn is implemented per-platform in agent_windows.go and agent_unix.go.

// expandHome replaces ~ with the user's home directory.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") || path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[1:])
	}
	return path
}

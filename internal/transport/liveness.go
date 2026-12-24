package transport

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// Timings are variables so tests can shorten them.
var (
	handshakeTimeout  = 20 * time.Second
	keepaliveInterval = 15 * time.Second
	// deadAfter is how long a connection may stay completely silent while a
	// reply is pending. Any received byte counts as life, so a large transfer
	// on a slow link is not mistaken for a dead connection.
	deadAfter = 30 * time.Second
)

var errConnDead = errors.New("connection is not responding")

// activityConn records when data was last received.
type activityConn struct {
	net.Conn
	lastRead  atomic.Int64
	interval  time.Duration
	deadAfter time.Duration
}

func newActivityConn(c net.Conn) *activityConn {
	a := &activityConn{Conn: c, interval: keepaliveInterval, deadAfter: deadAfter}
	a.lastRead.Store(time.Now().UnixNano())
	return a
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

// probe sends a keepalive and waits for the reply. It fails once nothing at
// all has been received for conn.deadAfter.
func probe(ctx context.Context, client *ssh.Client, conn *activityConn) error {
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()

	tick := time.NewTicker(conn.deadAfter / 10)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			last := time.Unix(0, conn.lastRead.Load())
			if last.Before(start) {
				last = start
			}
			if time.Since(last) > conn.deadAfter {
				return errConnDead
			}
		}
	}
}

// watch closes the client when the connection dies, which unblocks every
// command and file operation waiting on it.
func watch(client *ssh.Client, conn *activityConn) {
	closed := make(chan struct{})
	go func() {
		client.Wait()
		close(closed)
	}()
	go func() {
		tick := time.NewTicker(conn.interval)
		defer tick.Stop()
		for {
			select {
			case <-closed:
				return
			case <-tick.C:
				if err := probe(context.Background(), client, conn); err != nil {
					client.Close()
					return
				}
			}
		}
	}()
}

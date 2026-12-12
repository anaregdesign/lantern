package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// The Docker child forwards only TLS bytes to literal loopback inside the
// replacement. The regular transport still owns TLS and HTTP/2 on the host.
func dialRestartContainer(ctx context.Context, container string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !restartContainerID.MatchString(container) {
		return nil, errors.New("invalid replacement container ID")
	}
	stdin, send, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = stdin.Close() }()
	receive, stdout, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, send.Close())
	}
	defer func() { _ = stdout.Close() }()
	// HTTP transports can cancel a dial immediately after accepting its Conn.
	// The returned Conn owns the process, with an independent finite fallback.
	lifetime, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	command := exec.CommandContext(lifetime, "docker", "exec", "-i", container,
		"/bin/busybox", "timeout", "15", "/bin/busybox", "nc", "-w", "2", "127.0.0.1", "6380")
	command.Env = slices.DeleteFunc(os.Environ(), func(value string) bool {
		return strings.HasPrefix(value, "LANTERN_BENCH_AUTH_TOKEN=")
	})
	command.Stdin, command.Stdout = stdin, stdout
	if err := command.Start(); err != nil {
		cancel()
		return nil, errors.Join(err, send.Close(), receive.Close())
	}
	return &restartContainerConn{receive: receive, send: send, command: command, cancel: cancel}, nil
}

type restartContainerConn struct {
	receive *os.File
	send    *os.File
	command *exec.Cmd
	cancel  context.CancelFunc
	closed  sync.Once
}

func (c *restartContainerConn) Read(p []byte) (int, error)  { return c.receive.Read(p) }
func (c *restartContainerConn) Write(p []byte) (int, error) { return c.send.Write(p) }

func (c *restartContainerConn) Close() error {
	var err error
	c.closed.Do(func() {
		err = errors.Join(c.send.Close(), c.receive.Close())
		c.cancel()
		_ = c.command.Wait()
	})
	return err
}

func (*restartContainerConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (*restartContainerConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 6380}
}

func (c *restartContainerConn) SetDeadline(t time.Time) error {
	return errors.Join(c.SetReadDeadline(t), c.SetWriteDeadline(t))
}

func (c *restartContainerConn) SetReadDeadline(t time.Time) error {
	return c.receive.SetReadDeadline(t)
}
func (c *restartContainerConn) SetWriteDeadline(t time.Time) error { return c.send.SetWriteDeadline(t) }

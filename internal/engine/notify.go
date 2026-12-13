package engine

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ControlSocket returns the Unix domain socket path used to wake a running
// daemon immediately when CLI commands mutate accounts, pause flags, or state.
func ControlSocket(stateDir string) string {
	return filepath.Join(stateDir, "aisk.sock")
}

// Notify sends a best-effort wakeup message ("scan" or "wake <id>") to a
// running daemon for stateDir. If no daemon is listening it returns silently.
func Notify(stateDir, msg string) {
	sock := ControlSocket(stateDir)
	conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	_, _ = conn.Write([]byte(strings.TrimSpace(msg) + "\n"))
}

// ServeControl listens on ControlSocket(stateDir) until ctx ends and forwards
// wakeup messages to e. Callers must already hold DaemonLock for stateDir.
// Socket creation errors (for example a very long path on macOS) are logged
// and non-fatal because the daemon still falls back to periodic rescans.
func (e *Engine) ServeControl(ctx context.Context, stateDir string) {
	sock := ControlSocket(stateDir)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		e.opts.Logger.Warn("control socket dir failed; falling back to polling", "err", err)
		return
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		e.opts.Logger.Warn("control socket listen failed; falling back to polling", "path", sock, "err", err)
		return
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		e.opts.Logger.Warn("control socket chmod failed", "path", sock, "err", err)
	}
	defer func() {
		ln.Close()
		_ = os.Remove(sock)
	}()

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go e.handleControlConn(conn)
	}
}

func (e *Engine) handleControlConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 256), 4096)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "scan":
			e.TriggerScan()
		case strings.HasPrefix(line, "wake "):
			id := strings.TrimSpace(strings.TrimPrefix(line, "wake "))
			if id != "" {
				e.TriggerAccount(id)
			}
		}
	}
}

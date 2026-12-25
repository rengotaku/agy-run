package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// dbusProxyFilter talks to the D-Bus name that exposes Secret Service only.
// systemd1 (systemd-run) and all other names are not reachable through the
// proxy socket.
const dbusProxyFilter = "org.freedesktop.secrets"

// dbusProxySocketWait bounds how long StartDBusProxy waits for the proxy to
// create its listening socket.
const dbusProxySocketWait = 3 * time.Second

// DBusProxy is a private xdg-dbus-proxy process that exposes only
// org.freedesktop.secrets on a fresh 0700 temp directory. Only its socket is
// bind-mounted into bwrap; the original session bus socket is never exposed.
type DBusProxy struct {
	cmd    *exec.Cmd
	dir    string
	socket string
	once   sync.Once
}

// StartDBusProxy starts
//
//	xdg-dbus-proxy <addr> <tmpdir>/bus --filter --talk=org.freedesktop.secrets
//
// and waits up to 3 seconds for the proxy socket to appear. The temp directory
// is created fresh with mode 0700. On any failure before returning, the process
// and temp directory are cleaned up (fail closed). Callers must call Stop when
// the run ends on every exit path.
func StartDBusProxy(addr string) (*DBusProxy, error) {
	if addr == "" {
		return nil, fmt.Errorf("empty D-Bus address")
	}
	bin, err := exec.LookPath("xdg-dbus-proxy")
	if err != nil {
		return nil, fmt.Errorf("xdg-dbus-proxy not found: %w", err)
	}
	dir, err := os.MkdirTemp("", "agy-run-dbus-")
	if err != nil {
		return nil, fmt.Errorf("create proxy dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod proxy dir: %w", err)
	}
	socket := filepath.Join(dir, "bus")
	cmd := exec.Command(bin, addr, socket, "--filter", "--talk="+dbusProxyFilter)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start xdg-dbus-proxy: %w", err)
	}
	p := &DBusProxy{cmd: cmd, dir: dir, socket: socket}
	if err := p.waitSocket(dbusProxySocketWait); err != nil {
		p.Stop()
		return nil, err
	}
	return p, nil
}

func (p *DBusProxy) waitSocket(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		if _, err := os.Lstat(p.socket); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("xdg-dbus-proxy socket %s did not appear within %s", p.socket, limit)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Socket returns the private proxy socket path to expose to the sandbox.
func (p *DBusProxy) Socket() string {
	if p == nil {
		return ""
	}
	return p.socket
}

// Dir returns the private 0700 directory holding the proxy socket.
func (p *DBusProxy) Dir() string {
	if p == nil {
		return ""
	}
	return p.dir
}

// Stop kills the proxy process group, reaps the process, and removes the
// temporary directory. It is safe to call more than once and on a nil receiver.
func (p *DBusProxy) Stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			_ = p.cmd.Wait()
		}
		if p.dir != "" {
			_ = os.RemoveAll(p.dir)
		}
	})
}

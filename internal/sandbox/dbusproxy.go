package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// dbusProxyFilter talks to the D-Bus name that exposes Secret Service only.
// systemd1 (systemd-run) and all other names are not reachable through the
// proxy socket.
const dbusProxyFilter = "org.freedesktop.secrets"

// dbusProxySocketWait bounds how long StartDBusProxy waits for the proxy to
// become ready.
const dbusProxySocketWait = 3 * time.Second

const (
	dbusProxyStderrTail = 500
	dbusProxyReadyFD    = 3 // exec.Cmd.ExtraFiles[0]
)

// tailBuffer keeps only the last max bytes written to it. It is safe for
// concurrent Write/Tail because exec copies child stderr from a goroutine.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) Tail() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// DBusProxy is a private xdg-dbus-proxy process that exposes only
// org.freedesktop.secrets on a fresh 0700 temp directory. Only its socket is
// bind-mounted into bwrap; the original session bus socket is never exposed.
//
// The write end of a pipe is passed to the proxy as --fd=N, and agy-run keeps
// the read end open for the proxy's lifetime. xdg-dbus-proxy writes one byte
// when ready and exits when that fd's peer closes, so even a SIGKILL of
// agy-run tears the proxy down with it. The directory itself is removed by
// Stop, or by the next StartDBusProxy cleanup when the owner died abruptly.
type DBusProxy struct {
	cmd       *exec.Cmd
	dir       string
	socket    string
	pipeRead  *os.File
	lockFile  *os.File
	readyDone chan struct{}
	waitDone  chan struct{}
	waitErr   error
	once      sync.Once
}

// StartDBusProxy starts
//
//	xdg-dbus-proxy <addr> <tmpdir>/bus --filter --talk=org.freedesktop.secrets --fd=3
//
// in a fresh 0700 directory under XDG_RUNTIME_DIR when that directory is
// usable and the resulting socket path is at most 107 bytes; otherwise it
// falls back to os.TempDir(). If the socket path is too long in both places,
// it fails without starting the proxy. Before creating a directory it removes
// stale agy-run-dbus-* directories whose lock is free.
//
// On any failure before returning, the process, pipe, lock and temp directory
// are cleaned up (fail closed). Callers must call Stop when the run ends on
// every exit path.
func StartDBusProxy(addr string) (*DBusProxy, error) {
	if addr == "" {
		return nil, fmt.Errorf("empty D-Bus address")
	}
	bin, err := exec.LookPath("xdg-dbus-proxy")
	if err != nil {
		return nil, fmt.Errorf("xdg-dbus-proxy not found: %w", err)
	}

	cleanupStaleProxyDirs(dbusProxyDirPrefix)

	dir, socket, err := createProxyDir(dbusProxyDirPrefix, "bus")
	if err != nil {
		return nil, err
	}
	lockFile, err := lockProxyDir(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		releaseProxyDir(lockFile, dir)
		return nil, fmt.Errorf("create proxy pipe: %w", err)
	}

	stderr := &tailBuffer{max: dbusProxyStderrTail}
	cmd := exec.Command(bin, addr, socket, "--filter", "--talk="+dbusProxyFilter, "--fd="+strconv.Itoa(dbusProxyReadyFD))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = stderr
	cmd.ExtraFiles = []*os.File{pw}
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		releaseProxyDir(lockFile, dir)
		return nil, fmt.Errorf("start xdg-dbus-proxy: %w", err)
	}
	_ = pw.Close()

	p := &DBusProxy{
		cmd:       cmd,
		dir:       dir,
		socket:    socket,
		pipeRead:  pr,
		lockFile:  lockFile,
		readyDone: make(chan struct{}),
		waitDone:  make(chan struct{}),
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.waitDone)
	}()

	readyCh := make(chan error, 1)
	go func() {
		defer close(p.readyDone)
		var b [1]byte
		_, rerr := pr.Read(b[:])
		readyCh <- rerr
	}()

	if err := p.waitReady(dbusProxySocketWait, readyCh, stderr); err != nil {
		p.Stop()
		return nil, err
	}
	return p, nil
}

func (p *DBusProxy) waitReady(limit time.Duration, readyCh <-chan error, stderr *tailBuffer) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	describeExit := func() string {
		detail := stderr.Tail()
		if detail == "" && p.waitErr != nil {
			detail = p.waitErr.Error()
		}
		if detail == "" {
			detail = "no stderr output"
		}
		return fmt.Sprintf("xdg-dbus-proxy exited before ready: %s", detail)
	}

	for {
		select {
		case <-p.waitDone:
			return fmt.Errorf("%s", describeExit())
		default:
		}
		if _, err := os.Lstat(p.socket); err == nil {
			return nil
		}

		select {
		case <-p.waitDone:
			return fmt.Errorf("%s", describeExit())
		case err, ok := <-readyCh:
			if !ok {
				readyCh = nil
				continue
			}
			if err == nil {
				return nil
			}
			readyCh = nil
		case <-ticker.C:
		case <-timer.C:
			detail := stderr.Tail()
			if detail != "" {
				return fmt.Errorf("xdg-dbus-proxy did not become ready within %s: %s", limit, detail)
			}
			return fmt.Errorf("xdg-dbus-proxy socket %s did not become ready within %s", p.socket, limit)
		}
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

// Stop kills the proxy process group, reaps the process, closes the lifetime
// pipe and lock, and removes the temporary directory. It is safe to call more
// than once and on a nil receiver.
func (p *DBusProxy) Stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
		if p.pipeRead != nil {
			_ = p.pipeRead.Close()
		}
		if p.readyDone != nil {
			<-p.readyDone
		}
		if p.waitDone != nil {
			<-p.waitDone
		} else if p.cmd != nil {
			_ = p.cmd.Wait()
		}
		releaseProxyDir(p.lockFile, p.dir)
	})
}

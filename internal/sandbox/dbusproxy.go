package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	dbusProxyDirPrefix  = "agy-run-dbus-"
	dbusProxySocketMax  = 107 // sizeof(sockaddr_un.sun_path) - 1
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

	cleanupStaleDBusProxyDirs()

	dir, socket, err := createDBusProxyDir()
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

func releaseProxyDir(lockFile *os.File, dir string) {
	if lockFile != nil {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func dbusProxyCandidateBases() []string {
	var bases []string
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		bases = append(bases, xdg)
	}
	tmp := os.TempDir()
	for _, b := range bases {
		if filepath.Clean(b) == filepath.Clean(tmp) {
			return bases
		}
	}
	return append(bases, tmp)
}

func createDBusProxyDir() (string, string, error) {
	var candidates []string
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		if info, err := os.Stat(xdg); err == nil && info.IsDir() {
			candidates = append(candidates, xdg)
		}
	}
	tmp := os.TempDir()
	dup := false
	for _, b := range candidates {
		if filepath.Clean(b) == filepath.Clean(tmp) {
			dup = true
			break
		}
	}
	if !dup {
		candidates = append(candidates, tmp)
	}

	var lastErr error
	for _, base := range candidates {
		dir, err := os.MkdirTemp(base, dbusProxyDirPrefix)
		if err != nil {
			lastErr = err
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			lastErr = err
			continue
		}
		socket := filepath.Join(dir, "bus")
		if len(socket) > dbusProxySocketMax {
			_ = os.RemoveAll(dir)
			lastErr = fmt.Errorf("xdg-dbus-proxy socket path too long (%d bytes, max %d): %s",
				len(socket), dbusProxySocketMax, socket)
			continue
		}
		return dir, socket, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no writable directory for xdg-dbus-proxy socket")
	}
	return "", "", lastErr
}

func lockProxyDir(dir string) (*os.File, error) {
	// Create and lock the file under a temporary name first, then publish it as
	// "lock". A concurrent cleanup only treats a directory as stale when it has
	// a "lock" file whose flock it can acquire, so this order closes the window
	// between file creation and acquiring the lock.
	tmp, err := os.CreateTemp(dir, ".lock-*")
	if err != nil {
		return nil, fmt.Errorf("create proxy lock: %w", err)
	}
	tmpPath := tmp.Name()
	if err := syscall.Flock(int(tmp.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("lock proxy dir: %w", err)
	}
	lockPath := filepath.Join(dir, "lock")
	if err := os.Rename(tmpPath, lockPath); err != nil {
		_ = syscall.Flock(int(tmp.Fd()), syscall.LOCK_UN)
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("publish proxy lock: %w", err)
	}
	return tmp, nil
}

// cleanupStaleDBusProxyDirs removes leftover proxy directories in both the
// XDG_RUNTIME_DIR and os.TempDir() locations. Only directories named
// agy-run-dbus-*, owned by this user, containing a regular owned lock file
// whose flock can be acquired are removed; symlinks and other entries are
// left untouched.
func cleanupStaleDBusProxyDirs() {
	seen := map[string]bool{}
	for _, base := range dbusProxyCandidateBases() {
		clean := filepath.Clean(base)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		cleanupStaleDBusProxyDir(base)
	}
}

func cleanupStaleDBusProxyDir(base string) {
	if base == "" {
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	uid := uint32(os.Getuid())
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), dbusProxyDirPrefix) {
			continue
		}
		path := filepath.Join(base, ent.Name())
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != uid {
			continue
		}
		lockPath := filepath.Join(path, "lock")
		linfo, err := os.Lstat(lockPath)
		if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			continue
		}
		lst, ok := linfo.Sys().(*syscall.Stat_t)
		if !ok || lst.Uid != uid {
			continue
		}
		f, err := os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, 0)
		if err != nil {
			continue
		}
		finfo, ferr := f.Stat()
		if ferr != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
			_ = f.Close()
			continue
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			_ = os.RemoveAll(path)
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		}
		_ = f.Close()
	}
}

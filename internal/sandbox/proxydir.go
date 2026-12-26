package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	proxySocketMax     = 107 // sizeof(sockaddr_un.sun_path) - 1
	dbusProxyDirPrefix = "agy-run-dbus-"
	netProxyDirPrefix  = "agy-run-net-"
)

// proxyCandidateBases returns the directories searched for proxy sockets:
// XDG_RUNTIME_DIR first when set, then os.TempDir() (deduplicated).
func proxyCandidateBases() []string {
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

// createProxyDir creates a fresh 0700 directory under XDG_RUNTIME_DIR (if
// usable) or os.TempDir(), verified to hold a socket path of at most 107 bytes.
func createProxyDir(prefix, socketName string) (string, string, error) {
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
		dir, err := os.MkdirTemp(base, prefix)
		if err != nil {
			lastErr = err
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			lastErr = err
			continue
		}
		socket := filepath.Join(dir, socketName)
		if len(socket) > proxySocketMax {
			_ = os.RemoveAll(dir)
			lastErr = fmt.Errorf("proxy socket path too long (%d bytes, max %d): %s",
				len(socket), proxySocketMax, socket)
			continue
		}
		return dir, socket, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no writable directory for proxy socket")
	}
	return "", "", lastErr
}

// lockProxyDir creates and flocks <dir>/lock. The file is created under a
// temporary name and renamed into place after acquiring the lock so a
// concurrent cleanup never observes an unlocked "lock" file mid-setup.
func lockProxyDir(dir string) (*os.File, error) {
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

func releaseProxyDir(lockFile *os.File, dir string) {
	if lockFile != nil {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// cleanupStaleProxyDirs removes leftover directories with the given prefix in
// both XDG_RUNTIME_DIR and os.TempDir(). Only directories owned by this user
// containing a regular owned lock file whose flock can be acquired are removed.
func cleanupStaleProxyDirs(prefix string) {
	seen := map[string]bool{}
	for _, base := range proxyCandidateBases() {
		clean := filepath.Clean(base)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		cleanupStaleProxyDir(base, prefix)
	}
}

func cleanupStaleProxyDir(base, prefix string) {
	if base == "" {
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	uid := uint32(os.Getuid())
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), prefix) {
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

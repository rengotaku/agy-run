package sandbox

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// T4: 起動時に、ロックを取れる古い一時ディレクトリだけを片付ける。
func TestDBusProxyCleansStaleDirs(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)

	// (a) lock があり、誰も握っていない -> 消える
	unlocked := filepath.Join(base, "agy-run-dbus-unlocked")
	if err := os.Mkdir(unlocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unlocked, "lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// (b) lock を別の fd が握っている -> 残る
	locked := filepath.Join(base, "agy-run-dbus-locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedPath := filepath.Join(locked, "lock")
	if err := os.WriteFile(lockedPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(lockedPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = held.Close()
		t.Fatalf("hold lock: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
		_ = held.Close()
	})

	// (c) lock が無い -> 残る
	noLock := filepath.Join(base, "agy-run-dbus-nolock")
	if err := os.Mkdir(noLock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noLock, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	// (d) 名前の先頭が違う -> 残る
	otherName := filepath.Join(base, "other-dir")
	if err := os.Mkdir(otherName, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherName, "lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// (e) agy-run-dbus- で始まる symlink -> symlink も先も残る
	linkTarget := filepath.Join(base, "symlink-target")
	if err := os.Mkdir(linkTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkTarget, "keep.txt"), []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "agy-run-dbus-symlink")
	if err := os.Symlink(linkTarget, link); err != nil {
		t.Fatal(err)
	}

	// 起動に使う偽の中継（ソケットを作って待つだけ）。
	binDir := t.TempDir()
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\n: > \"$2\"\nwhile :; do sleep 1; done\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	if err != nil {
		t.Fatalf("StartDBusProxy: %v", err)
	}
	p.Stop()

	if _, err := os.Stat(unlocked); !os.IsNotExist(err) {
		t.Errorf("(a) unlocked stale dir %s still exists (err=%v)", unlocked, err)
	}
	if _, err := os.Stat(locked); err != nil {
		t.Errorf("(b) locked dir %s was removed: %v", locked, err)
	}
	if _, err := os.Stat(filepath.Join(noLock, "keep.txt")); err != nil {
		t.Errorf("(c) lock-less dir %s was touched: %v", noLock, err)
	}
	if _, err := os.Stat(filepath.Join(otherName, "lock")); err != nil {
		t.Errorf("(d) differently named dir %s was touched: %v", otherName, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("(e) symlink %s was removed or changed (info=%v, err=%v)", link, info, err)
	}
	if _, err := os.Stat(filepath.Join(linkTarget, "keep.txt")); err != nil {
		t.Errorf("(e) symlink target content was removed: %v", err)
	}
}

// T4 の補強: symlink の先に flock を取れる lock があっても、symlink には触れない。
func TestDBusProxyCleanupSkipsSymlinkWithLock(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)

	target := filepath.Join(base, "symlink-target-with-lock")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "agy-run-dbus-link-with-lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\n: > \"$2\"\nwhile :; do sleep 1; done\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	if err != nil {
		t.Fatalf("StartDBusProxy: %v", err)
	}
	p.Stop()

	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink %s with a lockable target was removed or changed (info=%v, err=%v)", link, info, err)
	}
	for _, f := range []string{filepath.Join(target, "lock"), filepath.Join(target, "keep.txt")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("symlink target file %s was removed: %v", f, err)
		}
	}
}

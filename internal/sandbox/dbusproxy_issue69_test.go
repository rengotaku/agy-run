package sandbox

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// mkdirAtLen creates a directory whose full path is exactly totalLen bytes.
func mkdirAtLen(t *testing.T, base string, totalLen int) string {
	t.Helper()
	base = filepath.Clean(base)
	path := base
	idx := 0
	for len(path) < totalLen {
		rem := totalLen - len(path) - 1
		if rem <= 0 {
			t.Fatalf("base %q is already too long for %d bytes", base, totalLen)
		}
		compLen := rem
		if compLen > 80 {
			compLen = 80
		}
		name := strings.Repeat(string(rune('a'+idx%26)), compLen)
		path = filepath.Join(path, name)
		idx++
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(path) != totalLen {
		t.Fatalf("directory %q has length %d, want %d", path, len(path), totalLen)
	}
	return path
}

func writeExecutable(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func proxyDirsIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "agy-run-dbus-") {
			out = append(out, ent.Name())
		}
	}
	return out
}

func waitDead(t *testing.T, pid int, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if !proxyPIDAlive(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d is still alive after %s", pid, limit)
}

// T1: TMPDIR が 120 文字でも、XDG_RUNTIME_DIR が短ければ中継はそこに作られる。
func TestDBusProxyUsesRuntimeDir(t *testing.T) {
	shortXDG := t.TempDir()
	longTMP := mkdirAtLen(t, t.TempDir(), 120)
	t.Setenv("XDG_RUNTIME_DIR", shortXDG)
	t.Setenv("TMPDIR", longTMP)

	p, err := StartDBusProxy("unix:path=" + filepath.Join(t.TempDir(), "session"))
	if err != nil {
		t.Fatalf("StartDBusProxy: %v", err)
	}
	defer p.Stop()
	if !withinDir(shortXDG, p.Socket()) {
		t.Fatalf("socket %q is not under XDG_RUNTIME_DIR %q (dir=%q)", p.Socket(), shortXDG, p.Dir())
	}
	if _, err := os.Stat(p.Socket()); err != nil {
		t.Fatalf("socket %s missing: %v", p.Socket(), err)
	}
	if len(p.Socket()) > 107 {
		t.Errorf("socket path length = %d, want <= 107", len(p.Socket()))
	}
}

// T2: XDG_RUNTIME_DIR が使えないときは TMPDIR に作る。両方長すぎれば起動しない。
func TestDBusProxyFallsBackAndRejectsLongPath(t *testing.T) {
	t.Run("XDG unset", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", "")
		t.Setenv("TMPDIR", tmpDir)
		p, err := StartDBusProxy("unix:path=" + filepath.Join(t.TempDir(), "session"))
		if err != nil {
			t.Fatalf("StartDBusProxy: %v", err)
		}
		defer p.Stop()
		if filepath.Dir(p.Dir()) != tmpDir {
			t.Errorf("proxy dir %q is not under TMPDIR %q", p.Dir(), tmpDir)
		}
	})

	t.Run("XDG nonexistent", func(t *testing.T) {
		tmpDir := t.TempDir()
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		t.Setenv("XDG_RUNTIME_DIR", missing)
		t.Setenv("TMPDIR", tmpDir)
		p, err := StartDBusProxy("unix:path=" + filepath.Join(t.TempDir(), "session"))
		if err != nil {
			t.Fatalf("StartDBusProxy: %v", err)
		}
		defer p.Stop()
		if filepath.Dir(p.Dir()) != tmpDir {
			t.Errorf("proxy dir %q is not under TMPDIR %q", p.Dir(), tmpDir)
		}
	})

	t.Run("XDG 120 chars", func(t *testing.T) {
		tmpDir := t.TempDir()
		longXDG := mkdirAtLen(t, t.TempDir(), 120)
		t.Setenv("XDG_RUNTIME_DIR", longXDG)
		t.Setenv("TMPDIR", tmpDir)
		p, err := StartDBusProxy("unix:path=" + filepath.Join(t.TempDir(), "session"))
		if err != nil {
			t.Fatalf("StartDBusProxy: %v", err)
		}
		defer p.Stop()
		if filepath.Dir(p.Dir()) != tmpDir {
			t.Errorf("proxy dir %q is not under TMPDIR %q", p.Dir(), tmpDir)
		}
		if left := proxyDirsIn(t, longXDG); len(left) != 0 {
			t.Errorf("long XDG_RUNTIME_DIR has leftover proxy dirs: %v", left)
		}
	})

	t.Run("both 120 chars", func(t *testing.T) {
		longXDG := mkdirAtLen(t, t.TempDir(), 120)
		longTMP := mkdirAtLen(t, t.TempDir(), 120)
		t.Setenv("XDG_RUNTIME_DIR", longXDG)
		t.Setenv("TMPDIR", longTMP)
		start := time.Now()
		p, err := StartDBusProxy("unix:path=" + filepath.Join(t.TempDir(), "session"))
		elapsed := time.Since(start)
		if err == nil || p != nil {
			if p != nil {
				p.Stop()
			}
			t.Fatalf("StartDBusProxy succeeded with two 120-char dirs; want error")
		}
		if elapsed >= time.Second {
			t.Errorf("long-path error took %s, want < 1s", elapsed)
		}
		msg := err.Error()
		if !strings.Contains(msg, "too long") && !strings.Contains(msg, "107") {
			t.Errorf("error %q does not explain path length", msg)
		}
		if left := proxyDirsIn(t, longXDG); len(left) != 0 {
			t.Errorf("long XDG_RUNTIME_DIR has leftover proxy dirs: %v", left)
		}
		if left := proxyDirsIn(t, longTMP); len(left) != 0 {
			t.Errorf("long TMPDIR has leftover proxy dirs: %v", left)
		}
	})
}

// T3 のヘルパー: 子プロセスとして StartDBusProxy を呼び、SIGKILL で殺されるのを待つ。
func TestDBusProxyHelperProcess(t *testing.T) {
	if os.Getenv("AGY_RUN_DBUS_PROXY_HELPER") != "1" {
		return
	}
	p, err := StartDBusProxy(os.Getenv("AGY_RUN_DBUS_PROXY_HELPER_ADDR"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	if err := os.WriteFile(os.Getenv("AGY_RUN_DBUS_PROXY_HELPER_PID"), []byte(strconv.Itoa(p.cmd.Process.Pid)), 0o600); err != nil {
		os.Exit(4)
	}
	if err := os.WriteFile(os.Getenv("AGY_RUN_DBUS_PROXY_HELPER_SOCK"), []byte(p.Socket()), 0o600); err != nil {
		os.Exit(5)
	}
	if err := os.WriteFile(os.Getenv("AGY_RUN_DBUS_PROXY_HELPER_READY"), []byte("ready"), 0o600); err != nil {
		os.Exit(6)
	}
	select {}
}

// T3: 本物の中継を起動したヘルパーを SIGKILL すると、中継も 2 秒以内に消える。
func TestDBusProxyStopsAfterParentSIGKILL(t *testing.T) {
	if _, err := exec.LookPath("xdg-dbus-proxy"); err != nil {
		t.Fatalf("xdg-dbus-proxy not found: %v", err)
	}
	xdgDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)
	t.Setenv("TMPDIR", tmpDir)

	work := t.TempDir()
	pidFile := filepath.Join(work, "proxy.pid")
	sockFile := filepath.Join(work, "proxy.sock")
	readyFile := filepath.Join(work, "ready")
	addr := "unix:path=" + filepath.Join(work, "session-bus")

	cmd := exec.Command(os.Args[0], "-test.run=^TestDBusProxyHelperProcess$")
	cmd.Env = append(os.Environ(),
		"AGY_RUN_DBUS_PROXY_HELPER=1",
		"AGY_RUN_DBUS_PROXY_HELPER_ADDR="+addr,
		"AGY_RUN_DBUS_PROXY_HELPER_PID="+pidFile,
		"AGY_RUN_DBUS_PROXY_HELPER_SOCK="+sockFile,
		"AGY_RUN_DBUS_PROXY_HELPER_READY="+readyFile,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not become ready; stderr: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read proxy pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad proxy pid %q: %v", pidBytes, err)
	}
	if !proxyPIDAlive(pid) {
		t.Fatalf("proxy pid %d is not alive before helper SIGKILL", pid)
	}
	sock, err := os.ReadFile(sockFile)
	if err != nil || len(sock) == 0 {
		t.Fatalf("socket path not recorded: %q (%v)", sock, err)
	}
	if _, err := os.Stat(string(sock)); err != nil {
		t.Fatalf("proxy socket %s missing: %v", sock, err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()
	waitDead(t, pid, 2*time.Second)
}

// T5 (sandbox): 偽の中継が stderr に出して exit 1 なら、1 秒以内に理由付きで失敗し、一時ディレクトリを残さない。
func TestDBusProxyFailsWithStderrDetail(t *testing.T) {
	xdgDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)
	t.Setenv("TMPDIR", tmpDir)
	binDir := t.TempDir()
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\necho boom-reason >&2\nexit 1\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	start := time.Now()
	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	elapsed := time.Since(start)
	if err == nil || p != nil {
		if p != nil {
			p.Stop()
		}
		t.Fatalf("StartDBusProxy succeeded; want failure")
	}
	if elapsed >= time.Second {
		t.Errorf("failure took %s, want < 1s", elapsed)
	}
	if !strings.Contains(err.Error(), "boom-reason") {
		t.Errorf("error %q does not contain boom-reason", err.Error())
	}
	if left := proxyDirsIn(t, xdgDir); len(left) != 0 {
		t.Errorf("XDG_RUNTIME_DIR has leftover proxy dirs: %v", left)
	}
	if left := proxyDirsIn(t, tmpDir); len(left) != 0 {
		t.Errorf("TMPDIR has leftover proxy dirs: %v", left)
	}
}

// T6: 1 バイトも書かずソケットも作らない偽の中継では、3 秒前後に失敗しプロセスも残らない。
func TestDBusProxyTimesOutWhenNeverReady(t *testing.T) {
	xdgDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)
	t.Setenv("TMPDIR", tmpDir)
	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "fake.pid")
	t.Setenv("FAKE_PROXY_PID_FILE", pidFile)
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\necho $$ > \"$FAKE_PROXY_PID_FILE\"\nwhile :; do sleep 1; done\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	start := time.Now()
	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	elapsed := time.Since(start)
	if err == nil || p != nil {
		if p != nil {
			p.Stop()
		}
		t.Fatalf("StartDBusProxy succeeded; want timeout error")
	}
	if elapsed < 2500*time.Millisecond || elapsed > 6*time.Second {
		t.Errorf("timeout took %s, want about 3s", elapsed)
	}
	pidBytes, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("read fake proxy pid: %v", rerr)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if perr != nil || pid <= 0 {
		t.Fatalf("bad fake proxy pid %q: %v", pidBytes, perr)
	}
	waitDead(t, pid, 2*time.Second)
	if left := proxyDirsIn(t, xdgDir); len(left) != 0 {
		t.Errorf("XDG_RUNTIME_DIR has leftover proxy dirs: %v", left)
	}
	if left := proxyDirsIn(t, tmpDir); len(left) != 0 {
		t.Errorf("TMPDIR has leftover proxy dirs: %v", left)
	}
}

// T8: Stop のあと、ディレクトリとプロセスが残らず、fd の数も起動前と同じ。
func TestDBusProxyStopLeavesNoFds(t *testing.T) {
	xdgDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)
	t.Setenv("TMPDIR", tmpDir)
	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "fake.pid")
	t.Setenv("FAKE_PROXY_PID_FILE", pidFile)
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\necho $$ > \"$FAKE_PROXY_PID_FILE\"\n: > \"$2\"\nwhile :; do sleep 1; done\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	countFDs := func() int {
		ents, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatalf("read /proc/self/fd: %v", err)
		}
		return len(ents)
	}
	before := countFDs()
	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	if err != nil {
		t.Fatalf("StartDBusProxy: %v", err)
	}
	sock := p.Socket()
	dir := p.Dir()
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read fake proxy pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad fake proxy pid %q: %v", pidBytes, err)
	}
	p.Stop()
	p.Stop()

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("proxy dir %s still exists after Stop (err=%v)", dir, err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("proxy socket %s still exists after Stop (err=%v)", sock, err)
	}
	waitDead(t, pid, 2*time.Second)
	after := countFDs()
	if after != before {
		t.Errorf("open fds after Stop = %d, want %d (before start)", after, before)
	}
}

// T2 の補強: 両方の置き場所でソケットのパスが長すぎるときは、中継を起動する前に拒否する。
func TestDBusProxyLongPathRejectsBeforeLaunch(t *testing.T) {
	longXDG := mkdirAtLen(t, t.TempDir(), 120)
	longTMP := mkdirAtLen(t, t.TempDir(), 120)
	t.Setenv("XDG_RUNTIME_DIR", longXDG)
	t.Setenv("TMPDIR", longTMP)

	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "launched")
	t.Setenv("FAKE_PROXY_MARKER", marker)
	// 仮に起動されたらソケット相当のファイルを作って居座り、StartDBusProxy が成功してしまう偽物。
	writeExecutable(t, binDir, "xdg-dbus-proxy", "#!/bin/sh\necho launched > \"$FAKE_PROXY_MARKER\"\n: > \"$2\"\nwhile :; do sleep 1; done\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	p, err := StartDBusProxy("unix:path=/tmp/nonexistent-bus")
	if err == nil || p != nil {
		if p != nil {
			p.Stop()
		}
		t.Fatalf("StartDBusProxy succeeded with two 120-char dirs; want error without launch")
	}
	if _, serr := os.Stat(marker); !os.IsNotExist(serr) {
		t.Errorf("xdg-dbus-proxy was launched despite long paths (marker stat err=%v)", serr)
	}
	if left := proxyDirsIn(t, longXDG); len(left) != 0 {
		t.Errorf("long XDG_RUNTIME_DIR has leftover proxy dirs: %v", left)
	}
	if left := proxyDirsIn(t, longTMP); len(left) != 0 {
		t.Errorf("long TMPDIR has leftover proxy dirs: %v", left)
	}
}

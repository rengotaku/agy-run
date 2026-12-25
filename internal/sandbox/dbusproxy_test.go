package sandbox

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func proxyPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// 偽の xdg-dbus-proxy を PATH に置き、呼び出し引数・PID・ソケットを記録する。
func writeFakeDBusProxy(t *testing.T) (logPath, pidPath string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "xdg-dbus-proxy")
	logPath = filepath.Join(dir, "calls.log")
	pidPath = filepath.Join(dir, "proxy.pid")
	script := `#!/bin/sh
echo call >> "$FAKE_PROXY_LOG"
for a in "$@"; do printf 'arg:%s\n' "$a" >> "$FAKE_PROXY_LOG"; done
echo $$ > "$FAKE_PROXY_PID"
: > "$2"
while :; do sleep 1; done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_PROXY_LOG", logPath)
	t.Setenv("FAKE_PROXY_PID", pidPath)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return logPath, pidPath
}

// 中継は --filter --talk=org.freedesktop.secrets だけで 1 回起動され、
// 0700 の新しい一時ディレクトリ内にソケットを作る。
func TestDBusProxyStartsWithSecretsOnly(t *testing.T) {
	logPath, pidPath := writeFakeDBusProxy(t)
	const addr = "unix:path=/run/user/1000/bus"

	p, err := StartDBusProxy(addr)
	if err != nil {
		t.Fatalf("StartDBusProxy: %v", err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			p.Stop()
		}
	})

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake proxy log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var calls int
	var args []string
	for _, ln := range lines {
		if ln == "call" {
			calls++
			continue
		}
		if a, ok := strings.CutPrefix(ln, "arg:"); ok {
			args = append(args, a)
		}
	}
	if calls != 1 {
		t.Errorf("xdg-dbus-proxy started %d time(s), want 1\nlog:\n%s", calls, data)
	}
	// 中継には --fd=3 が渡される。既存の引数並び（アドレス・ソケット・
	// フィルタ）が変わっていないことを確かめるため、--fd を分けてから
	// 下の wantArgs と突き合わせる。
	foundFD := false
	kept := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "--fd=") {
			foundFD = true
			if a != "--fd=3" {
				t.Errorf("proxy --fd arg = %q, want --fd=3", a)
			}
			continue
		}
		kept = append(kept, a)
	}
	if !foundFD {
		t.Errorf("proxy args missing --fd=3: %v", args)
	}
	args = kept
	wantArgs := []string{addr, p.Socket(), "--filter", "--talk=org.freedesktop.secrets"}
	if len(args) != len(wantArgs) {
		t.Errorf("proxy args = %v, want %v", args, wantArgs)
	} else {
		for i := range wantArgs {
			if args[i] != wantArgs[i] {
				t.Errorf("proxy arg[%d] = %q, want %q", i, args[i], wantArgs[i])
			}
		}
	}

	dirInfo, err := os.Stat(p.Dir())
	if err != nil {
		t.Fatalf("stat proxy dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("proxy dir perm = %o, want 700", dirInfo.Mode().Perm())
	}
	if filepath.Dir(p.Socket()) != p.Dir() || filepath.Base(p.Socket()) != "bus" {
		t.Errorf("proxy socket %s is not <dir>/bus (dir=%s)", p.Socket(), p.Dir())
	}
	if _, err := os.Stat(p.Socket()); err != nil {
		t.Errorf("proxy socket %s missing: %v", p.Socket(), err)
	}
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read proxy pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("proxy pid = %q (%v)", pidBytes, err)
	}

	p.Stop()
	stopped = true
	if proxyPIDAlive(pid) {
		t.Errorf("proxy pid %d still alive after Stop", pid)
	}
	if _, err := os.Stat(p.Dir()); !os.IsNotExist(err) {
		t.Errorf("proxy dir %s still exists after Stop (err=%v)", p.Dir(), err)
	}
}

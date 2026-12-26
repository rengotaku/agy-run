package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rengotaku/agy-run/internal/config"
	"github.com/rengotaku/agy-run/internal/netbridge"
)

func requireRealBwrap(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Fatalf("bwrap is required for NetIsolation integration tests: %v", err)
	}
}

func setupRealSandboxEnv(t *testing.T) (home, xdg, tmp string) {
	t.Helper()
	requireRealBwrap(t)
	shortDir := func() string {
		d, err := os.MkdirTemp("/tmp", "agn-")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		return d
	}
	home = newHome(t)
	xdg = shortDir()
	tmp = shortDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AGY_RUN_SANDBOX_NET", "")
	t.Setenv("AGY_RUN_SANDBOX_ALLOW_LOCAL", "")
	t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "1")
	t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("AGY_RUN_SANDBOX_RO_BINDS", "")
	t.Setenv("AGY_RUN_SANDBOX_RW_BINDS", "")
	t.Setenv("AGY_RUN_IDLE_LIMIT", "")
	t.Setenv("AGY_RUN_ABS_LIMIT", "")
	t.Setenv("AGY_RUN_POLL", "")
	t.Setenv("AGY_RUN_TOOL_REPEAT_LIMIT", "")
	return home, xdg, tmp
}

func writeAgyScript(t *testing.T, home, script string) {
	t.Helper()
	path := filepath.Join(home, ".local", "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(script, "#!/bin/sh\n") {
		script = "#!/bin/sh\nif [ \"$1\" = \"models\" ]; then exit 0; fi\n" + strings.TrimPrefix(script, "#!/bin/sh\n")
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func waitForFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("file %s was not created within %s", path, limit)
}

func pidsMatchingCmdline(substr string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		cmd := strings.ReplaceAll(string(b), "\x00", " ")
		if strings.Contains(cmd, substr) {
			out = append(out, pid)
		}
	}
	return out
}

func waitNoProcessMatching(t *testing.T, substr string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		pids := pidsMatchingCmdline(substr)
		if len(pids) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes still alive matching %q: %v", substr, pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func hostLANIPv4(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("net.Interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() {
				return v4.String()
			}
		}
	}
	t.Fatal("no non-loopback IPv4 interface found for LAN test")
	return ""
}

func assertNoNetProxyDirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), "agy-run-net-") {
				t.Errorf("leftover net proxy dir %s in %s", ent.Name(), dir)
			}
		}
	}
}

func startCountingServer(t *testing.T, network, addr string) (port int, hits *atomic.Int64, closeFn func()) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	var count atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		_, _ = w.Write([]byte("hit:" + r.URL.Path))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	closeFn = func() {
		_ = srv.Close()
		_ = ln.Close()
	}
	t.Cleanup(closeFn)
	port = ln.Addr().(*net.TCPAddr).Port
	return port, &count, closeFn
}

func parseEnvLine(body string) map[string]string {
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(ln, "ENV ") {
			var m map[string]string
			if err := json.Unmarshal([]byte(strings.TrimPrefix(ln, "ENV ")), &m); err == nil {
				return m
			}
		}
	}
	return nil
}

func parseNetLogLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read net log %s: %v", path, err)
	}
	var out []map[string]any
	for _, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if ln == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("bad net log line %q: %v", ln, err)
		}
		out = append(out, m)
	}
	return out
}

func netIsolationProbeScript(port int, lan string) string {
	return fmt.Sprintf(`#!/bin/sh
/usr/bin/python3 - <<'PY'
import json, os, socket
SERVER_PORT = %d
LAN_IP = %q

def raw(host, port, payload):
    s = None
    try:
        s = socket.create_connection((host, port), timeout=2)
        s.sendall(payload)
        data = s.recv(4096)
        return data.decode('utf-8', 'replace').split('\r\n', 1)[0]
    except Exception as e:
        return 'ERR ' + type(e).__name__
    finally:
        if s:
            s.close()

print('ENV', json.dumps({k: os.environ.get(k, '<unset>') for k in ['HTTP_PROXY','HTTPS_PROXY','http_proxy','https_proxy','NO_PROXY','no_proxy','NODE_USE_ENV_PROXY']}))
u = os.environ.get('HTTP_PROXY', '')
h = u.split('://', 1)[-1]
ph, pp = h.rsplit(':', 1)
pp = int(pp)

try:
    s = socket.create_connection(('127.0.0.1', SERVER_PORT), timeout=2)
    s.sendall(b'GET /direct HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n')
    data = s.recv(64)
    print('A_DIRECT_HIT', data.split(b'\r\n', 1)[0].decode('latin1'))
    s.close()
except Exception as e:
    print('A_DIRECT_FAIL', type(e).__name__)

print('B_CONNECT', raw(ph, pp, f'CONNECT 127.0.0.1:{SERVER_PORT} HTTP/1.1\r\nHost: 127.0.0.1:{SERVER_PORT}\r\n\r\n'.encode()))
print('C_HTTP', raw(ph, pp, f'GET http://127.0.0.1:{SERVER_PORT}/c HTTP/1.1\r\nHost: 127.0.0.1:{SERVER_PORT}\r\nConnection: close\r\n\r\n'.encode()))
print('D_LOCALHOST_NAME', raw(ph, pp, f'GET http://foo.localhost:{SERVER_PORT}/d HTTP/1.1\r\nHost: foo.localhost:{SERVER_PORT}\r\nConnection: close\r\n\r\n'.encode()))
print('E_LAN', raw(ph, pp, f'GET http://{LAN_IP}:{SERVER_PORT}/e HTTP/1.1\r\nHost: {LAN_IP}:{SERVER_PORT}\r\nConnection: close\r\n\r\n'.encode()))
PY
`, port, lan)
}

// T1: 隔離環境から同じ PC の 127.0.0.1 と LAN 側アドレスに届かないこと、
// 中継が 403 と blocked_local を返すこと、AGY_RUN_SANDBOX_NET=host では届くこと。
func TestNetIsolationBlocksHostAndLocalNetwork(t *testing.T) {
	t.Run("isolated", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		port, hits, _ := startCountingServer(t, "tcp4", "0.0.0.0:0")
		lan := hostLANIPv4(t)
		writeAgyScript(t, home, netIsolationProbeScript(port, lan))

		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if hits.Load() != 0 {
			t.Errorf("host server was reached %d time(s), want 0\nbody: %s", hits.Load(), r.Body)
		}
		if strings.Contains(r.Body, "A_DIRECT_HIT") {
			t.Errorf("direct TCP reached host server: %s", r.Body)
		}
		for _, prefix := range []string{"B_CONNECT", "C_HTTP", "D_LOCALHOST_NAME", "E_LAN"} {
			line := lineWithPrefix(r.Body, prefix)
			if !strings.Contains(line, "403") {
				t.Errorf("%s line = %q, want HTTP 403\nbody:\n%s", prefix, line, r.Body)
			}
		}
		env := parseEnvLine(r.Body)
		if env == nil {
			t.Fatalf("ENV line missing: %s", r.Body)
		}
		if !strings.HasPrefix(env["HTTP_PROXY"], "http://127.0.0.1:") {
			t.Errorf("HTTP_PROXY = %q, want http://127.0.0.1:<port>", env["HTTP_PROXY"])
		}
		for _, k := range []string{"HTTPS_PROXY", "http_proxy", "https_proxy"} {
			if env[k] != env["HTTP_PROXY"] {
				t.Errorf("%s = %q, want %q", k, env[k], env["HTTP_PROXY"])
			}
		}
		if env["NO_PROXY"] != "localhost,127.0.0.1,::1" || env["no_proxy"] != "localhost,127.0.0.1,::1" {
			t.Errorf("NO_PROXY/no_proxy = %q/%q, want localhost,127.0.0.1,::1", env["NO_PROXY"], env["no_proxy"])
		}
		if env["NODE_USE_ENV_PROXY"] != "1" {
			t.Errorf("NODE_USE_ENV_PROXY = %q, want 1", env["NODE_USE_ENV_PROXY"])
		}
		lines := parseNetLogLines(t, r.NetLog)
		blocked := 0
		for _, m := range lines {
			if e, _ := m["error"].(string); strings.HasPrefix(e, "blocked_local") {
				blocked++
			}
		}
		if blocked < 3 {
			t.Errorf("blocked_local log lines = %d, want >= 3 (log=%v)", blocked, lines)
		}
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	t.Run("host shares network and warns", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		t.Setenv("AGY_RUN_SANDBOX_NET", "host")
		port, hits, _ := startCountingServer(t, "tcp4", "0.0.0.0:0")
		lan := hostLANIPv4(t)
		writeAgyScript(t, home, netIsolationProbeScript(port, lan))

		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if hits.Load() == 0 {
			t.Errorf("host server was not reached in AGY_RUN_SANDBOX_NET=host mode\nbody: %s", r.Body)
		}
		if strings.Contains(r.Body, "A_DIRECT_FAIL") {
			t.Errorf("direct TCP did not reach host server in host mode: %s", r.Body)
		}
		if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "AGY_RUN_SANDBOX_NET=host") {
			t.Errorf("warnings = %v, want exactly 1 warning mentioning AGY_RUN_SANDBOX_NET=host", r.Warnings)
		}
		env := parseEnvLine(r.Body)
		if env == nil {
			t.Fatalf("ENV line missing: %s", r.Body)
		}
		for _, k := range []string{"NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY"} {
			if env[k] != "<unset>" {
				t.Errorf("%s = %q, want unset in host mode", k, env[k])
			}
		}
		assertNoNetProxyDirs(t, xdg, tmp)
	})
}

func lineWithPrefix(body, prefix string) string {
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(ln, prefix+" ") {
			return ln
		}
	}
	return ""
}

// T2: ポートを許可すると隔離環境の 127.0.0.1:<ポート> から届き、別のポートは届かない。
func TestNetIsolationAllowLocalPort(t *testing.T) {
	home, xdg, tmp := setupRealSandboxEnv(t)
	port1, hits1, _ := startCountingServer(t, "tcp4", "127.0.0.1:0")
	port2, hits2, _ := startCountingServer(t, "tcp4", "127.0.0.1:0")
	t.Setenv("AGY_RUN_SANDBOX_ALLOW_LOCAL", strconv.Itoa(port1))

	script := fmt.Sprintf(`#!/bin/sh
/usr/bin/python3 - <<'PY'
import os, socket
P1 = %d
P2 = %d
def raw(host, port, payload):
    s = None
    try:
        s = socket.create_connection((host, port), timeout=2)
        s.sendall(payload)
        data = s.recv(1024)
        return data.decode('utf-8', 'replace').split('\r\n', 1)[0]
    except Exception as e:
        return 'ERR ' + type(e).__name__
    finally:
        if s:
            s.close()
req1 = b'GET /p1 HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n'
req2 = b'GET /p2 HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n'
print('P1_DIRECT', raw('127.0.0.1', P1, req1))
print('P2_DIRECT', raw('127.0.0.1', P2, req2))
u = os.environ.get('HTTP_PROXY', '')
h = u.split('://', 1)[-1]
ph, pp = h.rsplit(':', 1)
pp = int(pp)
print('P2_PROXY', raw(ph, pp, f'GET http://127.0.0.1:{P2}/p2 HTTP/1.1\r\nHost: 127.0.0.1:{P2}\r\nConnection: close\r\n\r\n'.encode()))
PY
`, port1, port2)
	writeAgyScript(t, home, script)

	rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
	}
	r := parseResult(t, out)
	p1 := lineWithPrefix(r.Body, "P1_DIRECT")
	if !strings.Contains(p1, " 200 ") {
		t.Errorf("P1_DIRECT = %q, want 200\nbody:\n%s", p1, r.Body)
	}
	p2 := lineWithPrefix(r.Body, "P2_DIRECT")
	if !strings.HasPrefix(p2, "P2_DIRECT ERR ") {
		t.Errorf("P2_DIRECT = %q, want connection failure", p2)
	}
	p2p := lineWithPrefix(r.Body, "P2_PROXY")
	if !strings.Contains(p2p, "403") {
		t.Errorf("P2_PROXY = %q, want 403", p2p)
	}
	if hits1.Load() == 0 {
		t.Errorf("allowed port server was not reached")
	}
	if hits2.Load() != 0 {
		t.Errorf("unallowed port server was reached %d time(s) (p1=%d p2=%d)\nbody:\n%s", hits2.Load(), port1, port2, r.Body)
	}
	lines := parseNetLogLines(t, r.NetLog)
	foundAllowed := false
	for _, m := range lines {
		if e, _ := m["error"].(string); strings.HasPrefix(e, "blocked_local") {
			foundAllowed = true
		}
	}
	if !foundAllowed {
		t.Errorf("blocked_local line missing for unallowed port: %v", lines)
	}
	assertNoNetProxyDirs(t, xdg, tmp)
}

// T3: 隔離環境の中で立てたサーバーへ、中継の変数が設定されたままの curl が届く。
func TestNetIsolationInsideSandboxServerReachable(t *testing.T) {
	home, xdg, tmp := setupRealSandboxEnv(t)
	script := `#!/bin/sh
/usr/bin/python3 - <<'PY'
import http.server, os, subprocess, threading
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'local-ok')
    def log_message(self, *args):
        pass
srv = http.server.HTTPServer(('127.0.0.1', 0), H)
port = srv.server_port
th = threading.Thread(target=srv.serve_forever, daemon=True)
th.start()
print('ENV_HAS_PROXY', bool(os.environ.get('HTTP_PROXY')))
r = subprocess.run(['/usr/bin/curl', '-sS', '--max-time', '3', f'http://127.0.0.1:{port}/'], capture_output=True, text=True)
print('CURL_RC', r.returncode)
print('CURL_OUT', r.stdout)
srv.shutdown()
PY
`
	writeAgyScript(t, home, script)
	rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
	}
	r := parseResult(t, out)
	if !strings.Contains(r.Body, "ENV_HAS_PROXY True") {
		t.Errorf("proxy env missing inside sandbox:\n%s", r.Body)
	}
	if !strings.Contains(r.Body, "CURL_RC 0") || !strings.Contains(r.Body, "local-ok") {
		t.Errorf("local server was not reachable through curl with proxy env set:\n%s", r.Body)
	}
	assertNoNetProxyDirs(t, xdg, tmp)
}

// T4: 橋渡しの終了コード・標準出力・標準エラー・GH_TOKEN の受け渡しと、
// タイムアウト・SIGTERM のあとのプロセス/一時フォルダの後始末。
func TestNetIsolationBridgeBehavior(t *testing.T) {
	t.Run("exit codes and stdio", func(t *testing.T) {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
				home, xdg, tmp := setupRealSandboxEnv(t)
				writeAgyScript(t, home, fmt.Sprintf("#!/bin/sh\necho out-%d\necho err-%d >&2\nexit %d\n", code, code, code))
				rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
				if rc != code {
					t.Fatalf("rc = %d, want %d\nstdout: %s\nstderr: %s", rc, code, out, errb)
				}
				r := parseResult(t, out)
				if !strings.Contains(r.Body, fmt.Sprintf("out-%d", code)) {
					t.Errorf("body = %q, want out-%d", r.Body, code)
				}
				if !strings.Contains(errb, fmt.Sprintf("err-%d", code)) {
					t.Errorf("stderr = %q, want err-%d", errb, code)
				}
				assertNoNetProxyDirs(t, xdg, tmp)
			})
		}
	})

	t.Run("signal exit", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		writeAgyScript(t, home, "#!/bin/sh\nkill -TERM $$\n")
		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != 128+int(syscall.SIGTERM) {
			t.Fatalf("rc = %d, want %d\nstdout: %s\nstderr: %s", rc, 128+int(syscall.SIGTERM), out, errb)
		}
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	t.Run("GH_TOKEN passthrough", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		const tok = "bridge-dummy-token-xyz"
		t.Setenv("GH_TOKEN", tok)
		writeAgyScript(t, home, "#!/bin/sh\nprintf '%s' \"${GH_TOKEN:-MISSING}\"\n")
		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if r.Body != tok {
			t.Errorf("body = %q, want %q", r.Body, tok)
		}
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	startedScript := func(tag string) string {
		return fmt.Sprintf(`#!/bin/sh
echo started > "$HOME/.gemini/antigravity-cli/%s.started"
sleep 30
`, tag)
	}

	t.Run("idle timeout leaves no bridge child or temp dir", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		t.Setenv("AGY_RUN_IDLE_LIMIT", "1")
		t.Setenv("AGY_RUN_POLL", "1")
		writeAgyScript(t, home, startedScript("timeout"))
		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitStall {
			t.Fatalf("rc = %d, want %d\nstdout: %s\nstderr: %s", rc, config.ExitStall, out, errb)
		}
		if _, err := os.Stat(filepath.Join(home, ".gemini", "antigravity-cli", "timeout.started")); err != nil {
			t.Fatalf("agy stub did not start: %v", err)
		}
		waitNoProcessMatching(t, filepath.Join(home, ".local", "bin", "agy"), 2*time.Second)
		waitNoProcessMatching(t, xdg, 2*time.Second)
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	t.Run("SIGTERM leaves no bridge child or temp dir", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		writeAgyScript(t, home, startedScript("sigterm"))
		started := filepath.Join(home, ".gemini", "antigravity-cli", "sigterm.started")

		sigCh := make(chan os.Signal, 1)
		type res struct {
			rc  int
			out string
		}
		done := make(chan res, 1)
		go func() {
			cfg, _, err := config.Parse([]string{"--sandbox", "hang"}, os.Getenv)
			if err != nil {
				t.Errorf("parse: %v", err)
				return
			}
			var outBuf, errBuf bytes.Buffer
			rc := Run(cfg, Options{Stdout: &outBuf, Stderr: &errBuf, Home: home, Getenv: os.Getenv, Signals: sigCh})
			done <- res{rc: rc, out: outBuf.String()}
		}()

		waitForFile(t, started, 5*time.Second)
		sigCh <- syscall.SIGTERM
		select {
		case got := <-done:
			if got.rc != config.ExitForSignal(syscall.SIGTERM) {
				t.Fatalf("rc = %d, want %d\nstdout: %s", got.rc, config.ExitForSignal(syscall.SIGTERM), got.out)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after SIGTERM")
		}
		waitNoProcessMatching(t, filepath.Join(home, ".local", "bin", "agy"), 2*time.Second)
		waitNoProcessMatching(t, xdg, 2*time.Second)
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	t.Run("bridge start failure does not start child", func(t *testing.T) {
		home, xdg, tmp := setupRealSandboxEnv(t)
		marker := filepath.Join(home, ".gemini", "antigravity-cli", "child-ran")
		script := fmt.Sprintf(`#!/bin/sh
/tmp/.agy-run-net-bridge __net-bridge --socket /tmp/agy-run-missing-socket --allow-local '' --mode isolated -- /bin/sh -c 'echo ran > "%s"'
echo BRIDGE_RC=$?
`, marker)
		writeAgyScript(t, home, script)
		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if strings.Contains(r.Body, "BRIDGE_RC=0") || !strings.Contains(r.Body, "BRIDGE_RC=") {
			t.Errorf("body = %q, want nonzero BRIDGE_RC", r.Body)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("child was launched despite bridge failure (marker stat err=%v)", err)
		}
		assertNoNetProxyDirs(t, xdg, tmp)
	})

	t.Run("hidden subcommand outside sandbox exits 2", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], netbridge.HiddenCommand, "--socket", "/tmp/nope", "--allow-local", "", "--mode", "isolated", "--", "/bin/true")
		err := cmd.Run()
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("err = %v, want exit code 2", err)
		}
		if ee.ExitCode() != 2 {
			t.Errorf("exit code = %d, want 2", ee.ExitCode())
		}
	})
}

// 予備検証: 壊れた環境変数は agy/bwrap を起動せず exit 2 で止める。
func TestNetIsolationInvalidEnv(t *testing.T) {
	t.Run("invalid sandbox net", func(t *testing.T) {
		for _, bad := range []string{"bogus", "HOST", "bridge"} {
			t.Run(bad, func(t *testing.T) {
				home := newHome(t)
				stubPID := filepath.Join(t.TempDir(), "agy.pid")
				t.Setenv("STUB_BODY", "should not run")
				t.Setenv("STUB_PID_FILE", stubPID)
				t.Setenv("AGY_RUN_SANDBOX_NET", bad)
				t.Setenv("AGY_RUN_SANDBOX_ALLOW_LOCAL", "")
				rc, out, _ := runSandbox(t, home, []string{"hi"}, nil)
				if rc != config.ExitUsage {
					t.Fatalf("rc = %d, want 2\nstdout: %s", rc, out)
				}
				r := parseResult(t, out)
				if r.Error == nil || r.Error.Reason != "invalid_sandbox_net" {
					t.Fatalf("error = %+v, want invalid_sandbox_net", r.Error)
				}
				if !strings.Contains(r.Error.Detail, bad) {
					t.Errorf("detail = %q, want it to contain %q", r.Error.Detail, bad)
				}
				if r.Body != "" {
					t.Errorf("body = %q, want empty", r.Body)
				}
				if _, err := os.Stat(stubPID); !os.IsNotExist(err) {
					t.Errorf("agy stub was launched despite invalid env")
				}
			})
		}
	})

	t.Run("invalid allow local", func(t *testing.T) {
		for _, bad := range []string{"0", "65536", "abc", ":80", "http://x:80", "*", "*:80", "a:b:80"} {
			t.Run(bad, func(t *testing.T) {
				home := newHome(t)
				stubPID := filepath.Join(t.TempDir(), "agy.pid")
				t.Setenv("STUB_BODY", "should not run")
				t.Setenv("STUB_PID_FILE", stubPID)
				t.Setenv("AGY_RUN_SANDBOX_NET", "")
				t.Setenv("AGY_RUN_SANDBOX_ALLOW_LOCAL", bad)
				rc, out, _ := runSandbox(t, home, []string{"hi"}, nil)
				if rc != config.ExitUsage {
					t.Fatalf("rc = %d, want 2\nstdout: %s", rc, out)
				}
				r := parseResult(t, out)
				if r.Error == nil || r.Error.Reason != "invalid_allow_local" {
					t.Fatalf("error = %+v, want invalid_allow_local", r.Error)
				}
				if r.Error.Detail != bad {
					t.Errorf("detail = %q, want %q", r.Error.Detail, bad)
				}
				if r.Body != "" {
					t.Errorf("body = %q, want empty", r.Body)
				}
				if _, err := os.Stat(stubPID); !os.IsNotExist(err) {
					t.Errorf("agy stub was launched despite invalid env")
				}
			})
		}
	})
}

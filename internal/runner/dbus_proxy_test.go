package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rengotaku/agy-run/internal/config"
)

const fakeBwrapScript = `#!/bin/sh
if [ -n "$FAKE_BWRAP_LOG" ]; then
  echo call >> "$FAKE_BWRAP_LOG"
  for a in "$@"; do printf 'arg:%s\n' "$a" >> "$FAKE_BWRAP_LOG"; done
fi
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
exec "$@"
`

const fakeDBusProxyScript = `#!/bin/sh
if [ -n "$FAKE_PROXY_LOG" ]; then
  echo call >> "$FAKE_PROXY_LOG"
  for a in "$@"; do printf 'arg:%s\n' "$a" >> "$FAKE_PROXY_LOG"; done
fi
if [ -n "$FAKE_PROXY_PID" ]; then echo $$ > "$FAKE_PROXY_PID"; fi
if [ -n "$FAKE_PROXY_FAIL" ]; then exit 1; fi
if [ -n "$FAKE_PROXY_HOLDER" ]; then echo started > "$FAKE_PROXY_HOLDER"; fi
: > "$2"
while :; do sleep 1; done
`

// setupFakeSandboxBins puts fake bwrap / xdg-dbus-proxy first on PATH. PATH is
// kept otherwise intact so the shell stubs can use core utilities.
func setupFakeSandboxBins(t *testing.T, withProxy bool) (binDir, bwrapLog, proxyLog, proxyPID string) {
	t.Helper()
	binDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "bwrap"), []byte(fakeBwrapScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if withProxy {
		if err := os.WriteFile(filepath.Join(binDir, "xdg-dbus-proxy"), []byte(fakeDBusProxyScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bwrapLog = filepath.Join(binDir, "bwrap.log")
	proxyLog = filepath.Join(binDir, "proxy.log")
	proxyPID = filepath.Join(binDir, "proxy.pid")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_BWRAP_LOG", bwrapLog)
	t.Setenv("FAKE_PROXY_LOG", proxyLog)
	t.Setenv("FAKE_PROXY_PID", proxyPID)
	return binDir, bwrapLog, proxyLog, proxyPID
}

func runSandbox(t *testing.T, home string, argv []string, mutate func(*Options)) (int, string, string) {
	t.Helper()
	full := append([]string{"--sandbox"}, argv...)
	cfg, _, err := config.Parse(full, os.Getenv)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out, errb bytes.Buffer
	opt := Options{Stdout: &out, Stderr: &errb, Home: home, Getenv: os.Getenv}
	if mutate != nil {
		mutate(&opt)
	}
	rc := Run(cfg, opt)
	return rc, out.String(), errb.String()
}

// readPrefixedArgs returns every arg: line recorded by the fake binary.
func readPrefixedArgs(t *testing.T, path string) (calls int, args []string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if ln == "call" {
			calls++
			continue
		}
		if a, ok := strings.CutPrefix(ln, "arg:"); ok {
			args = append(args, a)
		}
	}
	return calls, args
}

func hasSeq(hay []string, needle ...string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		ok := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func proxyPIDFromFile(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read proxy pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad proxy pid %q: %v", b, err)
	}
	return pid
}

// 正常終了・時間切れ・SIGTERM のどの終わり方でも、中継プロセスと一時ディレクトリが残らない。
func TestDBusProxyIsStoppedOnEveryExit(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		home := newHome(t)
		t.Setenv("STUB_BODY", "ok")
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
		t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")
		_, _, proxyLog, proxyPID := setupFakeSandboxBins(t, true)

		rc, _, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
		}
		pid := proxyPIDFromFile(t, proxyPID)
		deadWithin(t, pid, 2*time.Second)
		calls, args := readPrefixedArgs(t, proxyLog)
		if calls < 1 {
			t.Fatalf("proxy was not started: %s", proxyLog)
		}
		if len(args) < 2 {
			t.Fatalf("proxy args incomplete: %v", args)
		}
		if _, err := os.Stat(filepath.Dir(args[1])); !os.IsNotExist(err) {
			t.Errorf("proxy temp dir %s still exists after normal exit (err=%v)", filepath.Dir(args[1]), err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		home := newHome(t)
		t.Setenv("STUB_BODY", "thinking")
		t.Setenv("STUB_SLEEP", "10")
		t.Setenv("AGY_RUN_IDLE_LIMIT", "1")
		t.Setenv("AGY_RUN_POLL", "1")
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
		t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")
		_, _, proxyLog, proxyPID := setupFakeSandboxBins(t, true)

		rc, _, errb := runSandbox(t, home, []string{"long"}, nil)
		if rc != config.ExitStall {
			t.Fatalf("rc = %d, want %d (stall)\nstderr: %s", rc, config.ExitStall, errb)
		}
		pid := proxyPIDFromFile(t, proxyPID)
		deadWithin(t, pid, 2*time.Second)
		_, args := readPrefixedArgs(t, proxyLog)
		if len(args) < 2 {
			t.Fatalf("proxy args incomplete: %v", args)
		}
		if _, err := os.Stat(filepath.Dir(args[1])); !os.IsNotExist(err) {
			t.Errorf("proxy temp dir %s still exists after timeout (err=%v)", filepath.Dir(args[1]), err)
		}
	})

	t.Run("SIGTERM", func(t *testing.T) {
		home := newHome(t)
		stubPID := filepath.Join(t.TempDir(), "agy.pid")
		t.Setenv("STUB_BODY", "working")
		t.Setenv("STUB_SLEEP", "30")
		t.Setenv("STUB_PID_FILE", stubPID)
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
		t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")
		_, _, proxyLog, proxyPID := setupFakeSandboxBins(t, true)

		sigCh := make(chan os.Signal, 1)
		type res struct {
			rc  int
			out string
		}
		done := make(chan res, 1)
		go func() {
			outBuf := &bytes.Buffer{}
			cfg, _, err := config.Parse([]string{"--sandbox", "hang"}, os.Getenv)
			if err != nil {
				t.Errorf("parse: %v", err)
				return
			}
			errb := &bytes.Buffer{}
			opt := Options{Stdout: outBuf, Stderr: errb, Home: home, Getenv: os.Getenv, Signals: sigCh}
			rc := Run(cfg, opt)
			done <- res{rc: rc, out: outBuf.String()}
		}()

		// Wait until both the proxy and stub agy are running, then send SIGTERM.
		_ = waitPIDFile(t, proxyPID)
		_ = waitPIDFile(t, stubPID)
		sigCh <- syscall.SIGTERM

		var got res
		select {
		case got = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after SIGTERM")
		}
		if got.rc != config.ExitForSignal(syscall.SIGTERM) {
			t.Fatalf("rc = %d, want %d\nstdout: %s", got.rc, config.ExitForSignal(syscall.SIGTERM), got.out)
		}
		pid := proxyPIDFromFile(t, proxyPID)
		deadWithin(t, pid, 2*time.Second)
		_, args := readPrefixedArgs(t, proxyLog)
		if len(args) < 2 {
			t.Fatalf("proxy args incomplete: %v", args)
		}
		if _, err := os.Stat(filepath.Dir(args[1])); !os.IsNotExist(err) {
			t.Errorf("proxy temp dir %s still exists after SIGTERM (err=%v)", filepath.Dir(args[1]), err)
		}
	})
}

// xdg-dbus-proxy が見つからないときは、agy を起動せず dbus_proxy_unavailable で失敗する。
func TestDBusProxyMissingFailsClosed(t *testing.T) {
	home := newHome(t)
	stubPID := filepath.Join(t.TempDir(), "agy.pid")
	t.Setenv("STUB_BODY", "should not run")
	t.Setenv("STUB_PID_FILE", stubPID)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
	t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")

	// Only fake bwrap on PATH: xdg-dbus-proxy is deliberately absent.
	binDir, bwrapLog, _, _ := setupFakeSandboxBins(t, false)
	t.Setenv("PATH", binDir)

	rc, out, _ := runSandbox(t, home, []string{"hi"}, nil)
	if rc != config.ExitUsage {
		t.Fatalf("rc = %d, want %d (usage)\nstdout: %s", rc, config.ExitUsage, out)
	}
	r := parseResult(t, out)
	if r.Error == nil || r.Error.Reason != "dbus_proxy_unavailable" {
		t.Fatalf("error.reason = %+v, want dbus_proxy_unavailable", r.Error)
	}
	if r.Body != "" {
		t.Errorf("body = %q, want empty (agy must not run)", r.Body)
	}
	if _, err := os.Stat(stubPID); !os.IsNotExist(err) {
		t.Errorf("agy stub was launched despite missing proxy (pid file exists)")
	}
	if _, err := os.Stat(bwrapLog); !os.IsNotExist(err) {
		t.Errorf("bwrap was launched despite missing proxy (log exists)")
	}
}

// AGY_RUN_SANDBOX_DBUS=full のときだけ元のソケットを渡し、warnings に 1 件出す。
// 既定は中継ソケットだけを見せ、元のソケットのパスを bwrap 引数に出さない。
func TestDBusFullNeedsExplicitEnv(t *testing.T) {
	const origBus = "/run/user/1000/orig-bus"

	t.Run("default uses filtered proxy", func(t *testing.T) {
		home := newHome(t)
		t.Setenv("STUB_BODY", "ok")
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
		t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+origBus)
		_, bwrapLog, proxyLog, proxyPID := setupFakeSandboxBins(t, true)

		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if len(r.Warnings) != 0 {
			t.Errorf("warnings = %v, want none in default proxy mode", r.Warnings)
		}
		proxyCalls, proxyArgs := readPrefixedArgs(t, proxyLog)
		if proxyCalls != 1 {
			t.Fatalf("proxy calls = %d, want 1", proxyCalls)
		}
		if len(proxyArgs) < 2 {
			t.Fatalf("proxy args = %v", proxyArgs)
		}
		proxySock := proxyArgs[1]
		_, bwrapArgs := readPrefixedArgs(t, bwrapLog)
		if !hasSeq(bwrapArgs, "--bind", proxySock, proxySock) {
			t.Errorf("missing proxy socket bind %s in bwrap args: %v", proxySock, bwrapArgs)
		}
		if !hasSeq(bwrapArgs, "--setenv", "DBUS_SESSION_BUS_ADDRESS", "unix:path="+proxySock) {
			t.Errorf("DBUS_SESSION_BUS_ADDRESS not pointed at proxy %s: %v", proxySock, bwrapArgs)
		}
		if strings.Contains(strings.Join(bwrapArgs, "\n"), origBus) {
			t.Errorf("original D-Bus socket leaked into bwrap args: %v", bwrapArgs)
		}
		pid := proxyPIDFromFile(t, proxyPID)
		deadWithin(t, pid, 2*time.Second)
	})

	t.Run("full only with explicit env", func(t *testing.T) {
		home := newHome(t)
		t.Setenv("STUB_BODY", "ok")
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("AGY_RUN_SANDBOX_DBUS", "full")
		t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+origBus)
		_, bwrapLog, proxyLog, _ := setupFakeSandboxBins(t, true)

		rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
		if rc != config.ExitOK {
			t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
		}
		r := parseResult(t, out)
		if len(r.Warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly 1 warning for full mode", r.Warnings)
		}
		if !strings.Contains(r.Warnings[0], "AGY_RUN_SANDBOX_DBUS=full") {
			t.Errorf("warning = %q, want mention of AGY_RUN_SANDBOX_DBUS=full", r.Warnings[0])
		}
		if _, err := os.Stat(proxyLog); !os.IsNotExist(err) {
			t.Errorf("proxy must not start in full mode (log exists: %v)", err)
		}
		_, bwrapArgs := readPrefixedArgs(t, bwrapLog)
		if !hasSeq(bwrapArgs, "--bind", origBus, origBus) {
			t.Errorf("missing original socket bind %s in bwrap args: %v", origBus, bwrapArgs)
		}
		if !hasSeq(bwrapArgs, "--setenv", "DBUS_SESSION_BUS_ADDRESS", "unix:path="+origBus) {
			t.Errorf("DBUS_SESSION_BUS_ADDRESS not original address: %v", bwrapArgs)
		}
	})
}

// AGY_RUN_SANDBOX_NO_DBUS=1 のときは中継も起動せず、D-Bus ソケットを渡さない。
func TestNoDBusDoesNotStartProxy(t *testing.T) {
	home := newHome(t)
	t.Setenv("STUB_BODY", "ok")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
	t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "1")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/orig-bus")
	_, bwrapLog, proxyLog, _ := setupFakeSandboxBins(t, true)

	rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
	}
	if _, err := os.Stat(proxyLog); !os.IsNotExist(err) {
		t.Errorf("proxy must not start when AGY_RUN_SANDBOX_NO_DBUS=1 (log exists: %v)", err)
	}
	_, bwrapArgs := readPrefixedArgs(t, bwrapLog)
	joined := strings.Join(bwrapArgs, "\n")
	if strings.Contains(joined, "orig-bus") {
		t.Errorf("D-Bus socket path must not be in bwrap args: %v", bwrapArgs)
	}
	if strings.Contains(joined, "DBUS_SESSION_BUS_ADDRESS") {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS must not be exported: %v", bwrapArgs)
	}
}

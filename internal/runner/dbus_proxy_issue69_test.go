package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rengotaku/agy-run/internal/config"
)

// T5 (runner): 中継の起動失敗は dbus_proxy_unavailable になり、stderr の内容が error.detail に入る。
func TestDBusProxyStderrDetailThroughRunner(t *testing.T) {
	home := newHome(t)
	stubPID := filepath.Join(t.TempDir(), "agy.pid")
	t.Setenv("STUB_BODY", "should not run")
	t.Setenv("STUB_PID_FILE", stubPID)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("AGY_RUN_SANDBOX_DBUS", "")
	t.Setenv("AGY_RUN_SANDBOX_NO_DBUS", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/tmp/nonexistent-session-bus")
	xdgDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)
	t.Setenv("TMPDIR", tmpDir)

	binDir, _, _, _ := setupFakeSandboxBins(t, true)
	script := "#!/bin/sh\necho boom-reason >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "xdg-dbus-proxy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	rc, out, errb := runSandbox(t, home, []string{"hi"}, nil)
	elapsed := time.Since(start)
	if rc != config.ExitUsage {
		t.Fatalf("rc = %d, want %d (usage)\nstdout: %s\nstderr: %s", rc, config.ExitUsage, out, errb)
	}
	if elapsed >= time.Second {
		t.Errorf("runner failure took %s, want < 1s", elapsed)
	}
	r := parseResult(t, out)
	if r.Error == nil || r.Error.Reason != "dbus_proxy_unavailable" {
		t.Fatalf("error = %+v, want dbus_proxy_unavailable", r.Error)
	}
	if !strings.Contains(r.Error.Detail, "boom-reason") {
		t.Errorf("error.detail = %q, want it to contain boom-reason", r.Error.Detail)
	}
	if _, err := os.Stat(stubPID); !os.IsNotExist(err) {
		t.Errorf("agy stub was launched despite proxy failure (pid file exists)")
	}
	for _, dir := range []string{xdgDir, tmpDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), "agy-run-dbus-") {
				t.Errorf("leftover proxy dir %s in %s", ent.Name(), dir)
			}
		}
	}
}

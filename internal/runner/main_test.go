package runner

import (
	"os"
	"testing"

	"github.com/rengotaku/agy-run/internal/netbridge"
)

func TestMain(m *testing.M) {
	if handled, code := netbridge.MaybeRun(os.Args[0], os.Args[1:]); handled {
		os.Exit(code)
	}
	// Test binaries are substituted for the real agy-run executable inside the
	// bwrap sandbox. Create the fixed bridge path used by fake-bwrap tests too;
	// real-bwrap tests bind the same executable to this path inside the sandbox.
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(netbridge.NetBridgePath)
		_ = os.Symlink(exe, netbridge.NetBridgePath)
	}
	// fake-bwrap scripts do not process bwrap's --setenv, so provide the
	// bridge-enable marker through the inherited environment as well.
	_ = os.Setenv("AGY_RUN_SANDBOX_BRIDGE", "1")
	code := m.Run()
	_ = os.Remove(netbridge.NetBridgePath)
	os.Exit(code)
}

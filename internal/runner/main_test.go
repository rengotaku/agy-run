package runner

import (
	"os"
	"syscall"
	"testing"

	"github.com/rengotaku/agy-run/internal/netbridge"
)

func TestMain(m *testing.M) {
	if handled, code := netbridge.MaybeRun(os.Args[0], os.Args[1:]); handled {
		os.Exit(code)
	}
	// The fixed bridge path is shared on the host for fake-bwrap tests. Hold an
	// exclusive lock while this test process owns it so concurrent runner test
	// processes (e.g. from another worktree) cannot delete or replace each
	// other's symlink mid-run.
	var lockFile *os.File
	if f, err := os.OpenFile(netbridge.NetBridgePath+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX) == nil {
			lockFile = f
		} else {
			_ = f.Close()
		}
	}
	exe, exeErr := os.Executable()
	if exeErr == nil {
		_ = os.Remove(netbridge.NetBridgePath)
		_ = os.Symlink(exe, netbridge.NetBridgePath)
	}
	// fake-bwrap scripts do not process bwrap's --setenv, so provide the
	// bridge-enable marker through the inherited environment as well.
	_ = os.Setenv("AGY_RUN_SANDBOX_BRIDGE", "1")
	code := m.Run()
	if target, err := os.Readlink(netbridge.NetBridgePath); err == nil && target == exe {
		_ = os.Remove(netbridge.NetBridgePath)
	}
	if lockFile != nil {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}
	os.Exit(code)
}

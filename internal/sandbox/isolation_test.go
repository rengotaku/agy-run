package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// -d なしでは作業フォルダを読み取り専用 (--ro-bind) で見せる。
func TestBuildArgsCwdIsReadOnlyWithoutDangerous(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()

	args := BuildArgs(Options{Home: home, Cwd: cwd})
	if !containsSeq(args, []string{"--ro-bind", cwd, cwd}) {
		t.Errorf("missing read-only cwd bind %s\nargs: %v", cwd, args)
	}
	if containsSeq(args, []string{"--bind", cwd, cwd}) {
		t.Errorf("cwd must not be writable without -d\nargs: %v", args)
	}
	if !containsSeq(args, []string{"--chdir", cwd}) {
		t.Errorf("missing --chdir %s\nargs: %v", cwd, args)
	}
}

// -d ありでは作業フォルダを今までどおり書き込み可 (--bind) にする。
func TestBuildArgsCwdIsWritableWithDangerous(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()

	args := BuildArgs(Options{Home: home, Cwd: cwd, Dangerous: true})
	if !containsSeq(args, []string{"--bind", cwd, cwd}) {
		t.Errorf("missing writable cwd bind %s\nargs: %v", cwd, args)
	}
	if containsSeq(args, []string{"--ro-bind", cwd, cwd}) {
		t.Errorf("cwd must not be read-only with -d\nargs: %v", args)
	}
	if !containsSeq(args, []string{"--chdir", cwd}) {
		t.Errorf("missing --chdir %s\nargs: %v", cwd, args)
	}
}

// git worktree の gitdir / commondir も作業フォルダと同じ読み書きモードに従う。
func TestBuildArgsGitdirFollowsCwdMode(t *testing.T) {
	root := t.TempDir()
	container := filepath.Join(root, "container")
	mainRepo := filepath.Join(container, "main")
	worktree := filepath.Join(container, "feat")
	gitdir := filepath.Join(mainRepo, ".git", "worktrees", "feat")
	commonDir := filepath.Join(mainRepo, ".git")
	for _, d := range []string{mainRepo, worktree, gitdir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	paths := []string{worktree, gitdir, commonDir}
	roArgs := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree})
	for _, p := range paths {
		if !containsSeq(roArgs, []string{"--ro-bind", p, p}) {
			t.Errorf("without -d: missing --ro-bind %s\nargs: %v", p, roArgs)
		}
		if containsSeq(roArgs, []string{"--bind", p, p}) {
			t.Errorf("without -d: %s must not be writable\nargs: %v", p, roArgs)
		}
	}

	rwArgs := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})
	for _, p := range paths {
		if !containsSeq(rwArgs, []string{"--bind", p, p}) {
			t.Errorf("with -d: missing --bind %s\nargs: %v", p, rwArgs)
		}
		if containsSeq(rwArgs, []string{"--ro-bind", p, p}) {
			t.Errorf("with -d: %s must not be read-only\nargs: %v", p, rwArgs)
		}
	}
}

// 作業フォルダ直下の実体 .unit/local だけは -d なしでも書き込み可で重ね、
// 作業フォルダの bind より後に並ぶ。
func TestBuildArgsUnitLocalStaysWritable(t *testing.T) {
	cwd := t.TempDir()
	local := filepath.Join(cwd, ".unit", "local")
	other := filepath.Join(cwd, ".unit", "other")
	for _, d := range []string{local, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	args := BuildArgs(Options{Home: t.TempDir(), Cwd: cwd})
	cwdIdx := seqIndex(args, []string{"--ro-bind", cwd, cwd})
	localIdx := seqIndex(args, []string{"--bind", local, local})
	if cwdIdx < 0 {
		t.Fatalf("missing read-only cwd bind: %v", args)
	}
	if localIdx < 0 {
		t.Fatalf("missing writable .unit/local bind %s: %v", local, args)
	}
	if localIdx <= cwdIdx {
		t.Errorf(".unit/local bind must come after cwd bind (cwd=%d local=%d)", cwdIdx, localIdx)
	}
	if containsSeq(args, []string{"--bind", other, other}) {
		t.Errorf(".unit/other must stay read-only: %v", args)
	}
	unit := filepath.Join(cwd, ".unit")
	if containsSeq(args, []string{"--bind", unit, unit}) {
		t.Errorf(".unit itself must not be bound writable: %v", args)
	}
}

// .unit か .unit/local が symlink なら、たとえディレクトリを指していても
// 書き込み可で重ねない。
func TestBuildArgsUnitLocalSymlinkIsNotBound(t *testing.T) {
	t.Run(".unit is symlink", func(t *testing.T) {
		cwd := t.TempDir()
		realUnit := filepath.Join(t.TempDir(), "real-unit")
		if err := os.MkdirAll(filepath.Join(realUnit, "local"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realUnit, filepath.Join(cwd, ".unit")); err != nil {
			t.Fatal(err)
		}

		args := BuildArgs(Options{Home: t.TempDir(), Cwd: cwd})
		if rw := rwBindsInto(args, cwd); len(rw) != 0 {
			t.Errorf(".unit symlink must not produce a writable bind: %v", rw)
		}
	})

	t.Run(".unit/local is symlink", func(t *testing.T) {
		cwd := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cwd, ".unit"), 0o755); err != nil {
			t.Fatal(err)
		}
		realLocal := filepath.Join(t.TempDir(), "real-local")
		if err := os.MkdirAll(realLocal, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realLocal, filepath.Join(cwd, ".unit", "local")); err != nil {
			t.Fatal(err)
		}

		args := BuildArgs(Options{Home: t.TempDir(), Cwd: cwd})
		if rw := rwBindsInto(args, cwd); len(rw) != 0 {
			t.Errorf(".unit/local symlink must not produce a writable bind: %v", rw)
		}
	})
}

// cwd が Home 自身または Home の祖先でも、~/.gemini の rw bind と
// ~/.local / ~/.gemini/config の ro bind が cwd の bind に隠されない。
func TestBuildArgsCwdContainsHomeKeepsHomeBindsOnTop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ancestor bool
	}{
		{name: "cwd is home"},
		{name: "cwd is ancestor of home", ancestor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			for _, d := range []string{home, filepath.Join(home, ".gemini"), filepath.Join(home, ".local")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cwd := home
			if tc.ancestor {
				cwd = root
			}
			args := BuildArgs(Options{Home: home, Cwd: cwd})

			cwdIdx := seqIndex(args, []string{"--ro-bind", cwd, cwd})
			if cwdIdx < 0 {
				t.Fatalf("missing read-only cwd bind: %v", args)
			}
			lastIdx := func(needle ...string) int {
				idx := -1
				for i := 0; i+len(needle) <= len(args); i++ {
					if containsSeq(args[i:i+len(needle)], needle) {
						idx = i
					}
				}
				return idx
			}
			gemini := filepath.Join(home, ".gemini")
			if idx := lastIdx("--bind", gemini, gemini); idx <= cwdIdx {
				t.Errorf("~/.gemini writable bind must come after cwd bind (cwd=%d gemini=%d)\nargs: %v", cwdIdx, idx, args)
			}
			local := filepath.Join(home, ".local")
			if idx := lastIdx("--ro-bind", local, local); idx <= cwdIdx {
				t.Errorf("~/.local read-only bind must come after cwd bind (cwd=%d local=%d)\nargs: %v", cwdIdx, idx, args)
			}
		})
	}
}

// 中継ソケットだけを bind し、元の D-Bus ソケットのパスは引数に出さない。
func TestBuildArgsBindsProxySocketNotRealBus(t *testing.T) {
	const origBus = "/run/user/1000/real-bus"
	proxySock := filepath.Join(t.TempDir(), "bus")
	args := BuildArgs(Options{
		Home:            t.TempDir(),
		DBusAddress:     "unix:path=" + origBus + ",guid=abc",
		DBusProxySocket: proxySock,
	})

	if !containsSeq(args, []string{"--bind", proxySock, proxySock}) {
		t.Errorf("missing proxy socket bind %s\nargs: %v", proxySock, args)
	}
	if !containsSeq(args, []string{"--setenv", "DBUS_SESSION_BUS_ADDRESS", "unix:path=" + proxySock}) {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS must point at the proxy socket\nargs: %v", args)
	}
	if strings.Contains(strings.Join(args, "\n"), origBus) {
		t.Errorf("original D-Bus socket path leaked into args: %v", args)
	}
}

package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func countBindTo(args []string, dst string) int {
	n := 0
	for i := 0; i+2 < len(args); i++ {
		if (args[i] == "--ro-bind" || args[i] == "--bind") && args[i+2] == dst {
			n++
		}
	}
	return n
}

func assertNoConfigDirBind(t *testing.T, args []string, home string) {
	t.Helper()
	cfgDir := filepath.Join(home, ".config")
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--ro-bind" || args[i] == "--bind" {
			if args[i+1] == cfgDir || args[i+2] == cfgDir {
				t.Errorf("~/.config itself must not be bound: %v", args[i:i+3])
			}
		}
	}
}

// T7: mise の config.toml があるときだけ、そのファイル 1 つを読み取り専用で見せる。
func TestBuildArgsMiseConfig(t *testing.T) {
	t.Run("regular file", func(t *testing.T) {
		home := t.TempDir()
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte("go = \"1.25\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args := BuildArgs(Options{Home: home})
		if !containsSeq(args, []string{"--ro-bind", cfg, cfg}) {
			t.Errorf("missing --ro-bind %s %s\nargs: %v", cfg, cfg, args)
		}
		if n := countBindTo(args, cfg); n != 1 {
			t.Errorf("binds to %s = %d, want exactly 1\nargs: %v", cfg, n, args)
		}
		if n := countBindTo(args, filepath.Join(home, ".config", "mise")); n != 0 {
			t.Errorf("mise directory itself must not be bound\nargs: %v", args)
		}
		assertNoConfigDirBind(t, args, home)
	})

	t.Run("symlink to regular file", func(t *testing.T) {
		home := t.TempDir()
		realFile := filepath.Join(t.TempDir(), "real-config.toml")
		if err := os.WriteFile(realFile, []byte("go = \"1.25\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, cfg); err != nil {
			t.Fatal(err)
		}
		args := BuildArgs(Options{Home: home})
		if !containsSeq(args, []string{"--ro-bind", realFile, cfg}) {
			t.Errorf("missing --ro-bind %s %s\nargs: %v", realFile, cfg, args)
		}
		if n := countBindTo(args, cfg); n != 1 {
			t.Errorf("binds to %s = %d, want exactly 1\nargs: %v", cfg, n, args)
		}
		assertNoConfigDirBind(t, args, home)
	})

	t.Run("missing", func(t *testing.T) {
		home := t.TempDir()
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		args := BuildArgs(Options{Home: home})
		if n := countBindTo(args, cfg); n != 0 {
			t.Errorf("bind to missing mise config present\nargs: %v", args)
		}
		assertNoConfigDirBind(t, args, home)
	})

	t.Run("directory", func(t *testing.T) {
		home := t.TempDir()
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		args := BuildArgs(Options{Home: home})
		if n := countBindTo(args, cfg); n != 0 {
			t.Errorf("bind to directory mise config present\nargs: %v", args)
		}
		assertNoConfigDirBind(t, args, home)
	})

	t.Run("broken symlink", func(t *testing.T) {
		home := t.TempDir()
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing-target"), cfg); err != nil {
			t.Fatal(err)
		}
		args := BuildArgs(Options{Home: home})
		if n := countBindTo(args, cfg); n != 0 {
			t.Errorf("bind to broken symlink mise config present\nargs: %v", args)
		}
		assertNoConfigDirBind(t, args, home)
	})

	t.Run("symlink to directory", func(t *testing.T) {
		home := t.TempDir()
		cfg := filepath.Join(home, ".config", "mise", "config.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		targetDir := t.TempDir()
		if err := os.Symlink(targetDir, cfg); err != nil {
			t.Fatal(err)
		}
		args := BuildArgs(Options{Home: home})
		if n := countBindTo(args, cfg); n != 0 {
			t.Errorf("bind to mise config symlink pointing at a directory present\nargs: %v", args)
		}
		assertNoConfigDirBind(t, args, home)
	})
}

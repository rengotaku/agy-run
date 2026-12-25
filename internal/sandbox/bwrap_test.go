package sandbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// containsSeq reports whether needle appears in a, in order, as a contiguous
// slice (like strings.Contains but for []string args).
func containsSeq(a, needle []string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(a); i++ {
		match := true
		for j := range needle {
			if a[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestBuildArgsStaticSystemFlags(t *testing.T) {
	home := t.TempDir()
	args := BuildArgs(Options{Home: home})

	for _, want := range [][]string{
		{"--unshare-all", "--share-net"},
		{"--ro-bind", "/usr", "/usr"},
		{"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"},
		{"--ro-bind-try", "/etc/resolv.conf", "/etc/resolv.conf"},
		{"--ro-bind-try", "/etc/hosts", "/etc/hosts"},
		{"--ro-bind-try", "/etc/passwd", "/etc/passwd"},
		{"--ro-bind-try", "/etc/group", "/etc/group"},
		{"--ro-bind-try", "/etc/machine-id", "/etc/machine-id"},
		{"--ro-bind-try", "/etc/localtime", "/etc/localtime"},
		{"--ro-bind-try", "/etc/timezone", "/etc/timezone"},
		{"--clearenv"},
	} {
		if !containsSeq(args, want) {
			t.Errorf("args missing %v\nfull args: %v", want, args)
		}
	}
}

func TestBuildArgsHomeCwdEnvTail(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()

	got := BuildArgs(Options{
		Home:          home,
		Cwd:           cwd,
		Dangerous:     true,
		XDGRuntimeDir: "/run/user/1000",
		DBusAddress:   "unix:path=/run/user/1000/bus,guid=abc",
		PathEnv:       "/usr/bin:/bin",
		ProxyAddr:     "http://127.0.0.1:12345",
	})

	// D-Bus socket bind (extracted from DBUS_SESSION_BUS_ADDRESS).
	if !containsSeq(got, []string{"--bind", "/run/user/1000/bus", "/run/user/1000/bus"}) {
		t.Errorf("missing D-Bus socket bind\nargs: %v", got)
	}
	// cwd bind + chdir.
	if !containsSeq(got, []string{"--bind", cwd, cwd}) {
		t.Errorf("missing cwd bind\nargs: %v", got)
	}
	if !containsSeq(got, []string{"--chdir", cwd}) {
		t.Errorf("missing --chdir\nargs: %v", got)
	}

	// The clearenv+setenv tail is fully deterministic from Options — assert it
	// exactly (golden), since none of it depends on the host's own filesystem.
	want := []string{
		"--clearenv",
		"--setenv", "HOME", home,
		"--setenv", "PATH", "/usr/bin:/bin",
		"--setenv", "XDG_RUNTIME_DIR", "/run/user/1000",
		"--setenv", "DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus,guid=abc",
		"--setenv", "HTTPS_PROXY", "http://127.0.0.1:12345",
		"--setenv", "HTTP_PROXY", "http://127.0.0.1:12345",
		"--setenv", "https_proxy", "http://127.0.0.1:12345",
		"--setenv", "http_proxy", "http://127.0.0.1:12345",
		"--setenv", "TERM", "dumb",
	}
	tail := got[len(got)-len(want):]
	if len(tail) != len(want) {
		t.Fatalf("tail length = %d, want %d\ntail: %v", len(tail), len(want), tail)
	}
	for i := range want {
		if tail[i] != want[i] {
			t.Errorf("tail[%d] = %q, want %q\nfull tail: %v", i, tail[i], want[i], tail)
		}
	}
}

func TestBuildArgsNoDBusAddressOmitsSocketBindAndEnv(t *testing.T) {
	got := BuildArgs(Options{Home: t.TempDir(), ProxyAddr: "http://127.0.0.1:1"})
	for _, s := range got {
		if s == "DBUS_SESSION_BUS_ADDRESS" {
			t.Fatalf("DBUS_SESSION_BUS_ADDRESS should not appear when DBusAddress is empty: %v", got)
		}
	}
}

func TestBuildArgsExtraBinds(t *testing.T) {
	home := t.TempDir()
	got := BuildArgs(Options{
		Home:         home,
		ExtraROBinds: []string{"/a/ro"},
		ExtraRWBinds: []string{"/b/rw"},
	})
	if !containsSeq(got, []string{"--ro-bind", "/a/ro", "/a/ro"}) {
		t.Errorf("missing extra ro bind\nargs: %v", got)
	}
	if !containsSeq(got, []string{"--bind", "/b/rw", "/b/rw"}) {
		t.Errorf("missing extra rw bind\nargs: %v", got)
	}
}

func TestBuildArgsGeminiConfigSymlinksResolveToRealPaths(t *testing.T) {
	home := t.TempDir()
	realTarget := t.TempDir() // simulates a dotfiles checkout living elsewhere
	skillsReal := filepath.Join(realTarget, "skills.json")
	if err := os.WriteFile(skillsReal, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(skillsReal, filepath.Join(cfgDir, "skills.json")); err != nil {
		t.Fatal(err)
	}

	got := BuildArgs(Options{Home: home})
	if !containsSeq(got, []string{"--ro-bind", skillsReal, skillsReal}) {
		t.Errorf("expected ro-bind of resolved symlink target %s\nargs: %v", skillsReal, got)
	}
	// The dangling symlink path itself must not be bound (only the resolved target).
	danglingArg := filepath.Join(cfgDir, "skills.json")
	if containsSeq(got, []string{"--ro-bind", danglingArg, danglingArg}) {
		t.Errorf("did not expect a bind of the symlink path itself\nargs: %v", got)
	}
}

func TestBuildArgsGitWorktreeBindsGitdirAndCommondir(t *testing.T) {
	container := t.TempDir()
	mainRepo := filepath.Join(container, "main")
	worktree := filepath.Join(container, "feat")
	gitdir := filepath.Join(mainRepo, ".git", "worktrees", "feat")

	for _, d := range []string{mainRepo, worktree, gitdir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commonDir := filepath.Join(mainRepo, ".git")
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})

	if !containsSeq(got, []string{"--bind", worktree, worktree}) {
		t.Errorf("missing cwd bind\nargs: %v", got)
	}
	if !containsSeq(got, []string{"--bind", gitdir, gitdir}) {
		t.Errorf("missing gitdir bind\nargs: %v", got)
	}
	if !containsSeq(got, []string{"--bind", commonDir, commonDir}) {
		t.Errorf("missing commondir bind\nargs: %v", got)
	}
}

func TestBuildArgsGitWorktreeOutsideContainerNotBound(t *testing.T) {
	root := t.TempDir()
	container := filepath.Join(root, "container")
	worktree := filepath.Join(container, "feat")
	// gitdir resolves under a sibling of container (not under it) — must not
	// be trusted/bound (only gitdir/commondir under cwd's parent are).
	elsewhereRoot := filepath.Join(root, "elsewhere-root")
	gitdir := filepath.Join(elsewhereRoot, "some-gitdir")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})
	if containsSeq(got, []string{"--bind", gitdir, gitdir}) {
		t.Errorf("did not expect gitdir outside container to be bound\nargs: %v", got)
	}
}

func TestParseBindListFiltersMissingPaths(t *testing.T) {
	existing := t.TempDir()
	if got := ParseBindList(""); got != nil {
		t.Errorf("empty input = %v, want nil", got)
	}
	got := ParseBindList(existing + ":/definitely/does/not/exist/xyz")
	if len(got) != 1 || got[0] != existing {
		t.Errorf("ParseBindList = %v, want [%s]", got, existing)
	}
}

func TestDbusSocketPath(t *testing.T) {
	cases := map[string]string{
		"unix:path=/run/user/1000/bus,guid=abc": "/run/user/1000/bus",
		"unix:path=/run/user/1000/bus":          "/run/user/1000/bus",
		"":                                      "",
		"tcp:host=127.0.0.1,port=1234":          "",
		"unix:abstract=/foo,guid=abc":           "",
	}
	for in, want := range cases {
		if got := dbusSocketPath(in); got != want {
			t.Errorf("dbusSocketPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWithinDir(t *testing.T) {
	if !withinDir("/a/b", "/a/b") {
		t.Error("base itself should be within")
	}
	if !withinDir("/a/b", "/a/b/c") {
		t.Error("child should be within")
	}
	if withinDir("/a/b", "/a/bc") {
		t.Error("sibling with shared prefix should not be within")
	}
	if withinDir("/a/b", "/c/d") {
		t.Error("unrelated path should not be within")
	}
}

func TestBuildArgsBinLibSymlinkOrRoBind(t *testing.T) {
	// /bin, /lib, /lib64, /sbin vary by distro (usrmerge symlink vs real dir);
	// whichever this host has, BuildArgs must faithfully mirror it: a
	// --symlink for a symlink, a --ro-bind for a real directory, nothing for a
	// path that does not exist on this host at all.
	got := BuildArgs(Options{Home: t.TempDir()})
	for _, ln := range []string{"/bin", "/lib", "/lib64", "/sbin"} {
		info, err := os.Lstat(ln)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			real, everr := filepath.EvalSymlinks(ln)
			if everr != nil {
				continue
			}
			if !containsSeq(got, []string{"--symlink", real, ln}) {
				t.Errorf("expected --symlink %s %s\nargs: %v", real, ln, got)
			}
		} else if info.IsDir() {
			if !containsSeq(got, []string{"--ro-bind", ln, ln}) {
				t.Errorf("expected --ro-bind %s %s\nargs: %v", ln, ln, got)
			}
		}
	}
}

// Case 1 (issue #25): GHTokenFD == 0 (no token) — neither --ro-bind-data nor
// the old --setenv GH_TOKEN <value> form may appear.
func TestBuildArgsGHTokenFDZeroOmitsRoBindDataAndSetenv(t *testing.T) {
	got := BuildArgs(Options{Home: t.TempDir()})
	for i, s := range got {
		if s == "--ro-bind-data" {
			t.Fatalf("--ro-bind-data should not appear when GHTokenFD is 0: %v (index %d)", got, i)
		}
		if s == "--setenv" && i+1 < len(got) && got[i+1] == "GH_TOKEN" {
			t.Fatalf("--setenv GH_TOKEN should not appear: %v (index %d)", got, i)
		}
	}
}

// Case 2 (issue #25): GHTokenFD == 3 (token present, fd 3 is where
// exec.Cmd.ExtraFiles[0] lands in the child) — BuildArgs must add
// --perms 0600 --file 3 <fixed secret path> and must never fall back to
// --setenv GH_TOKEN <value> (that argv leak is exactly the vulnerability this
// issue fixes). It must also never use --ro-bind-data: that flag creates a
// bind mount, and `rm -f` on a bind-mount point always fails with EBUSY
// regardless of ro/rw, so the one-shot delete in WrapExecWithSecretEnv would
// silently no-op and leave the secret file readable for the sandboxed
// process's whole lifetime (codex review on issue #25 PR).
func TestBuildArgsGHTokenFDAddsRoBindData(t *testing.T) {
	got := BuildArgs(Options{Home: t.TempDir(), GHTokenFD: 3})
	if !containsSeq(got, []string{"--perms", "0600", "--file", "3", GHTokenSecretPath}) {
		t.Errorf("expected --perms 0600 --file 3 %s\nargs: %v", GHTokenSecretPath, got)
	}
	for i, s := range got {
		if s == "--setenv" && i+1 < len(got) && got[i+1] == "GH_TOKEN" {
			t.Fatalf("--setenv GH_TOKEN must not reappear: %v (index %d)", got, i)
		}
		if s == "--ro-bind-data" {
			t.Fatalf("--ro-bind-data must not be used for the GH_TOKEN secret (rm -f would EBUSY on a bind-mount point): %v (index %d)", got, i)
		}
	}
}

// Case 3 (issue #25): Options must not hold a plaintext-token field (a string
// field meant to carry the token's real value) — the sandbox package must be
// structurally unable to touch the token's value, only its fd number.
func TestOptionsHasNoPlaintextGHTokenField(t *testing.T) {
	typ := reflect.TypeOf(Options{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Name == "GHTokenFD" {
			continue
		}
		if strings.Contains(strings.ToLower(f.Name), "token") && f.Type.Kind() == reflect.String {
			t.Fatalf("Options must not hold a plaintext token field: %s (%s)", f.Name, f.Type)
		}
	}
	fdField, ok := typ.FieldByName("GHTokenFD")
	if !ok {
		t.Fatal("Options must have a GHTokenFD field")
	}
	if fdField.Type.Kind() != reflect.Int {
		t.Errorf("GHTokenFD type = %s, want int", fdField.Type)
	}
}

// Case 4 (issue #25): WrapExecWithSecretEnv must build the sh -c wrapper argv
// with the secret path / env var only inside the script text (no token value
// involved at this layer at all — it only ever sees an fd number, not a
// string), and argv[0]/rest passed as "$0"/"$@" positional parameters.
func TestWrapExecWithSecretEnvFormat(t *testing.T) {
	argv := []string{"/path/to/agy", "-p", "hello world"}
	got := WrapExecWithSecretEnv("/tmp/.agy-run-gh-token", "GH_TOKEN", argv)

	want := []string{
		"/bin/sh", "-c",
		`export GH_TOKEN="$(cat /tmp/.agy-run-gh-token)"; rm -f /tmp/.agy-run-gh-token; exec "$0" "$@"`,
		"/path/to/agy", "-p", "hello world",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("WrapExecWithSecretEnv =\n%v\nwant\n%v", got, want)
	}
}

func TestWrapExecWithSecretEnvEmptyArgvReturnsUnchanged(t *testing.T) {
	got := WrapExecWithSecretEnv("/tmp/.agy-run-gh-token", "GH_TOKEN", nil)
	if got != nil {
		t.Errorf("WrapExecWithSecretEnv(nil argv) = %v, want nil", got)
	}
}

func TestBuildArgsEmptyOptionsProducesNoHomeOrCwdBinds(t *testing.T) {
	got := BuildArgs(Options{})
	joined := strings.Join(got, " ")
	if strings.Contains(joined, "--chdir") {
		t.Errorf("no cwd given, --chdir should be absent: %v", got)
	}
}

func seqIndex(a, needle []string) int {
	for i := 0; i+len(needle) <= len(a); i++ {
		if containsSeq(a[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// roBindsInto collects --ro-bind entries whose destination lies under dir.
func roBindsInto(args []string, dir string) [][2]string {
	var out [][2]string
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--ro-bind" && withinDir(dir, args[i+2]) {
			out = append(out, [2]string{args[i+1], args[i+2]})
		}
	}
	return out
}

// rwBindsInto collects --bind entries whose destination lies under dir.
func rwBindsInto(args []string, dir string) [][2]string {
	var out [][2]string
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--bind" && withinDir(dir, args[i+2]) {
			out = append(out, [2]string{args[i+1], args[i+2]})
		}
	}
	return out
}

func setupLedgerContainer(t *testing.T) (container, worktree, policyReal string) {
	t.Helper()
	container = t.TempDir()
	worktree = filepath.Join(container, "feat")
	mustMkdirAll(t, worktree)
	mustWriteFile(t, filepath.Join(container, ".worktrees.json"), "{}\n")
	policyReal = filepath.Join(t.TempDir(), "ai-policy.md")
	mustWriteFile(t, policyReal, "policy\n")
	mustMkdirAll(t, filepath.Join(container, ".wt"))
	if err := os.Symlink(policyReal, filepath.Join(container, ".wt", "ai-policy.md")); err != nil {
		t.Fatal(err)
	}
	return container, worktree, policyReal
}

func TestBuildArgsWorktreeLedgerIsReadOnly(t *testing.T) {
	container, worktree, policyReal := setupLedgerContainer(t)
	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})

	ledger := filepath.Join(container, ".worktrees.json")
	policyPath := filepath.Join(container, ".wt", "ai-policy.md")

	cwdIdx := seqIndex(got, []string{"--bind", worktree, worktree})
	ledgerIdx := seqIndex(got, []string{"--ro-bind", ledger, ledger})
	policyIdx := seqIndex(got, []string{"--ro-bind", policyReal, policyPath})
	if cwdIdx < 0 {
		t.Fatalf("missing cwd bind: %v", got)
	}
	if ledgerIdx < 0 {
		t.Errorf("missing ledger ro-bind %s: %v", ledger, got)
	}
	if policyIdx < 0 {
		t.Errorf("missing policy ro-bind %s -> %s: %v", policyReal, policyPath, got)
	}
	if ledgerIdx >= 0 && ledgerIdx <= cwdIdx {
		t.Errorf("ledger ro-bind must come after cwd bind (cwd=%d ledger=%d)", cwdIdx, ledgerIdx)
	}
	if policyIdx >= 0 && policyIdx <= cwdIdx {
		t.Errorf("policy ro-bind must come after cwd bind (cwd=%d policy=%d)", cwdIdx, policyIdx)
	}
	for _, bad := range [][]string{
		{"--bind", ledger, ledger},
		{"--bind", policyPath, policyPath},
		{"--bind", policyReal, policyPath},
		{"--bind", policyReal, policyReal},
	} {
		if containsSeq(got, bad) {
			t.Errorf("expected no writable bind %v: %v", bad, got)
		}
	}

	ro := roBindsInto(got, container)
	if len(ro) != 2 {
		t.Fatalf("expected exactly 2 ro-binds into container, got %v", ro)
	}
	rw := rwBindsInto(got, container)
	if len(rw) != 1 || rw[0] != [2]string{worktree, worktree} {
		t.Errorf("expected only the cwd rw bind into container, got %v", rw)
	}
	if ro[0] != [2]string{ledger, ledger} && ro[1] != [2]string{ledger, ledger} {
		t.Errorf("ledger ro-bind missing from %v", ro)
	}
	if ro[0] != [2]string{policyReal, policyPath} && ro[1] != [2]string{policyReal, policyPath} {
		t.Errorf("policy ro-bind (%s -> %s) missing from %v", policyReal, policyPath, ro)
	}
}

func TestBuildArgsLedgerFromNestedCwd(t *testing.T) {
	container, worktree, policyReal := setupLedgerContainer(t)
	nested := filepath.Join(worktree, "a", "b", "deep")
	mustMkdirAll(t, nested)

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: nested, Dangerous: true})
	ledger := filepath.Join(container, ".worktrees.json")
	policyPath := filepath.Join(container, ".wt", "ai-policy.md")

	cwdIdx := seqIndex(got, []string{"--bind", nested, nested})
	ledgerIdx := seqIndex(got, []string{"--ro-bind", ledger, ledger})
	policyIdx := seqIndex(got, []string{"--ro-bind", policyReal, policyPath})
	if cwdIdx < 0 {
		t.Fatalf("missing nested cwd bind: %v", got)
	}
	if ledgerIdx < 0 || policyIdx < 0 {
		t.Fatalf("ledger/policy ro-binds missing from nested cwd: %v", got)
	}
	if ledgerIdx <= cwdIdx || policyIdx <= cwdIdx {
		t.Errorf("ledger/policy ro-binds must come after nested cwd bind (cwd=%d ledger=%d policy=%d)", cwdIdx, ledgerIdx, policyIdx)
	}
	ro := roBindsInto(got, container)
	if len(ro) != 2 {
		t.Errorf("expected exactly 2 ro-binds into container, got %v", ro)
	}
	rw := rwBindsInto(got, container)
	if len(rw) != 1 || rw[0] != [2]string{nested, nested} {
		t.Errorf("expected only the nested cwd rw bind into container, got %v", rw)
	}
}

func TestBuildArgsLedgerWithoutPolicy(t *testing.T) {
	container := t.TempDir()
	worktree := filepath.Join(container, "feat")
	mustMkdirAll(t, worktree)
	ledger := filepath.Join(container, ".worktrees.json")
	mustWriteFile(t, ledger, "{}\n")

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})
	if !containsSeq(got, []string{"--ro-bind", ledger, ledger}) {
		t.Errorf("ledger ro-bind missing: %v", got)
	}
	ro := roBindsInto(got, container)
	if len(ro) != 1 || ro[0] != [2]string{ledger, ledger} {
		t.Errorf("expected only the ledger ro-bind, got %v", ro)
	}
	if strings.Contains(strings.Join(got, "\n"), "ai-policy.md") {
		t.Errorf("policy path must not appear when policy does not exist: %v", got)
	}
}

func TestBuildArgsNoLedgerAddsNothing(t *testing.T) {
	container := t.TempDir()
	worktree := filepath.Join(container, "feat")
	mustMkdirAll(t, worktree)
	// A policy alone (without a ledger) must not be exposed either.
	mustMkdirAll(t, filepath.Join(container, ".wt"))
	mustWriteFile(t, filepath.Join(container, ".wt", "ai-policy.md"), "policy\n")

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})
	if ro := roBindsInto(got, container); len(ro) != 0 {
		t.Errorf("no ledger means no extra ro-binds, got %v", ro)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, ".worktrees.json") {
		t.Errorf("ledger name must not appear without a ledger: %v", got)
	}
	if strings.Contains(joined, "ai-policy.md") {
		t.Errorf("policy must not be bound without a ledger: %v", got)
	}
}

func TestBuildArgsLedgerSearchStopsAtHome(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cwd := filepath.Join(home, "repo", "wt")
	mustMkdirAll(t, cwd)
	mustWriteFile(t, filepath.Join(home, ".worktrees.json"), "{}\n")
	mustWriteFile(t, filepath.Join(root, ".worktrees.json"), "{}\n")

	got := BuildArgs(Options{Home: home, Cwd: cwd, Dangerous: true})
	if ro := roBindsInto(got, home); len(ro) != 0 {
		t.Errorf("ledger at Home itself must not be exposed, got %v", ro)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, ".worktrees.json") {
		t.Errorf("ledger at or above Home must not be exposed: %v", got)
	}

	atHome := BuildArgs(Options{Home: home, Cwd: home, Dangerous: true})
	if strings.Contains(strings.Join(atHome, "\n"), ".worktrees.json") {
		t.Errorf("cwd=Home must not expose a ledger above Home: %v", atHome)
	}
}

func TestBuildArgsLedgerDoesNotExposeSiblings(t *testing.T) {
	container, worktree, policyReal := setupLedgerContainer(t)
	sibling := filepath.Join(container, "sibling-wt")
	mustMkdirAll(t, sibling)
	mustWriteFile(t, filepath.Join(sibling, "secret.txt"), "sibling\n")
	otherPolicy := filepath.Join(container, ".wt", "other-policy.md")
	mustWriteFile(t, otherPolicy, "other\n")
	notes := filepath.Join(container, ".wt", "notes.txt")
	mustWriteFile(t, notes, "notes\n")

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree, Dangerous: true})
	joined := strings.Join(got, "\n")
	for _, forbidden := range []string{sibling, otherPolicy, notes, "secret.txt", "other-policy.md", "notes.txt"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("unexpected exposure of %s in args: %v", forbidden, got)
		}
	}
	ro := roBindsInto(got, container)
	policyPath := filepath.Join(container, ".wt", "ai-policy.md")
	ledger := filepath.Join(container, ".worktrees.json")
	if len(ro) != 2 {
		t.Errorf("expected only ledger+policy ro-binds, got %v", ro)
	}
	for _, b := range ro {
		if b != [2]string{ledger, ledger} && b != [2]string{policyReal, policyPath} {
			t.Errorf("unexpected ro-bind into container: %v", b)
		}
	}
}

func TestBuildArgsLedgerUnderHome(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, "repo")
	worktree := filepath.Join(container, "feat")
	mustMkdirAll(t, worktree)
	ledger := filepath.Join(container, ".worktrees.json")
	mustWriteFile(t, ledger, "{}\n")
	policyReal := filepath.Join(home, "dotfiles", "ai-policy.md")
	mustMkdirAll(t, filepath.Dir(policyReal))
	mustWriteFile(t, policyReal, "policy\n")
	mustMkdirAll(t, filepath.Join(container, ".wt"))
	policyPath := filepath.Join(container, ".wt", "ai-policy.md")
	if err := os.Symlink(policyReal, policyPath); err != nil {
		t.Fatal(err)
	}

	got := BuildArgs(Options{Home: home, Cwd: worktree, Dangerous: true})
	if !containsSeq(got, []string{"--ro-bind", ledger, ledger}) {
		t.Errorf("ledger ro-bind missing under Home: %v", got)
	}
	if !containsSeq(got, []string{"--ro-bind", policyReal, policyPath}) {
		t.Errorf("policy ro-bind missing under Home: %v", got)
	}
	rw := rwBindsInto(got, container)
	if len(rw) != 1 || rw[0] != [2]string{worktree, worktree} {
		t.Errorf("expected only the cwd rw bind into container, got %v", rw)
	}
}

func TestBuildArgsLedgerSearchStopsAtHomeSymlink(t *testing.T) {
	root := t.TempDir()
	homeReal := filepath.Join(root, "real-home")
	mustMkdirAll(t, homeReal)
	homeLink := filepath.Join(root, "home")
	if err := os.Symlink(homeReal, homeLink); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(homeReal, ".worktrees.json"), "{}\n")
	cwd := filepath.Join(homeReal, "repo", "wt")
	mustMkdirAll(t, cwd)

	// Home given as symlink, cwd via the real path.
	got := BuildArgs(Options{Home: homeLink, Cwd: cwd})
	if strings.Contains(strings.Join(got, "\n"), ".worktrees.json") {
		t.Errorf("ledger at symlinked Home must not be exposed: %v", got)
	}
	// Home given as real path, cwd via the symlinked path.
	cwdViaLink := filepath.Join(homeLink, "repo", "wt")
	got2 := BuildArgs(Options{Home: homeReal, Cwd: cwdViaLink})
	if strings.Contains(strings.Join(got2, "\n"), ".worktrees.json") {
		t.Errorf("ledger at Home via symlink path must not be exposed: %v", got2)
	}
}

func TestBuildArgsLedgerSearchStopsAtWorldWritableDir(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	mustMkdirAll(t, shared)
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(shared, ".worktrees.json")
	mustWriteFile(t, ledger, "{}\n")
	worktree := filepath.Join(shared, "wt")
	mustMkdirAll(t, worktree)

	got := BuildArgs(Options{Home: t.TempDir(), Cwd: worktree})
	if strings.Contains(strings.Join(got, "\n"), ".worktrees.json") {
		t.Errorf("ledger in a world-writable dir must not be exposed: %v", got)
	}
}

// リポジトリに仕込まれた台帳と symlink で、鍵などのファイルを見せないこと。
func TestBuildArgsLedgerInsideRepositoryIsIgnored(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, "repo")
	wt := filepath.Join(container, "main")
	secret := filepath.Join(home, ".ssh", "id_demo.md")
	cwd := filepath.Join(wt, "sub", "deep")
	for _, d := range []string{filepath.Join(wt, ".git"), filepath.Join(wt, ".wt"), filepath.Dir(secret), cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(container, ".worktrees.json"), filepath.Join(wt, ".worktrees.json"), secret} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(wt, ".wt", "ai-policy.md")); err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(BuildArgs(Options{Home: home, Cwd: cwd}), "\n")
	if strings.Contains(joined, "id_demo") {
		t.Errorf("リポジトリの中の symlink の先が見えている: %s", joined)
	}
	ledger := filepath.Join(container, ".worktrees.json")
	if !strings.Contains(joined, "--ro-bind\n"+ledger+"\n"+ledger) {
		t.Errorf("本物の入れ物の台帳が見えていない: %s", joined)
	}
}

func TestBuildArgsLedgerPolicyMustBeMarkdown(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, "repo")
	cwd := filepath.Join(container, "main")
	secret := filepath.Join(home, ".ssh", "id_demo")
	for _, d := range []string{cwd, filepath.Join(container, ".wt"), filepath.Dir(secret)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(container, ".worktrees.json"), secret} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(container, ".wt", "ai-policy.md")); err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(BuildArgs(Options{Home: home, Cwd: cwd}), "\n")
	if strings.Contains(joined, "id_demo") {
		t.Errorf(".md でない実体が見えている: %s", joined)
	}
	if !strings.Contains(joined, filepath.Join(container, ".worktrees.json")) {
		t.Errorf("台帳が見えていない: %s", joined)
	}
}

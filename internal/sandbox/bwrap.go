// Package sandbox implements bwrap (bubblewrap) filesystem and network
// isolation for a sandboxed agy run, plus a forward proxy (netlog.go) that
// records every HTTP(S) connection and refuses only targets on the host or a
// local/private network (see the accompanying "sandbox" section in README.md and issue
// #11 for the PoC this codifies).
package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/rengotaku/agy-run/internal/netbridge"
)

// GHTokenSecretPath is the fixed destination bwrap writes the GH_TOKEN value
// to inside the sandbox (via --perms 0600 --file, see BuildArgs) when
// Options.GHTokenFD is set. It never appears in bwrap's own argv alongside a
// secret value — only this fixed path and an fd *number* do — so the token
// itself cannot leak through /proc/<pid>/cmdline (issue #25).
const GHTokenSecretPath = "/tmp/.agy-run-gh-token"

// Options are the already-resolved runtime values BuildArgs needs. Callers
// (internal/runner) gather these from os.UserHomeDir / env / the run's cwd;
// BuildArgs itself stays a pure function of Options plus whatever it reads
// from Home/Cwd to resolve the PoC-verified bind list (git-worktree
// gitdir/commondir, ~/.gemini/config symlink targets).
type Options struct {
	Home          string // os.UserHomeDir()
	Cwd           string // working directory to sandbox into (ro-bind unless Dangerous, + --chdir)
	XDGRuntimeDir string // XDG_RUNTIME_DIR to export inside the sandbox
	DBusAddress   string // DBUS_SESSION_BUS_ADDRESS ("" = not forwarded/bound)
	// DBusProxySocket, when non-empty, is the only D-Bus socket exposed to the
	// sandbox (a filtered xdg-dbus-proxy socket listening on a private 0700
	// directory). BuildArgs binds this instead of the original socket extracted
	// from DBusAddress and sets DBUS_SESSION_BUS_ADDRESS to unix:path=<proxy>.
	// The original socket path must never reach bwrap's argv in this mode.
	DBusProxySocket string
	// Dangerous mirrors -d (--dangerously-skip-permissions): when true cwd and
	// worktree gitdir/commondir are writable (--bind); when false (default) they
	// are read-only (--ro-bind), with only a real .unit/local directory overlaid
	// writable so cw can keep recording conversations.
	Dangerous bool
	PathEnv   string // PATH to forward (--setenv PATH)
	ProxyAddr string // "http://127.0.0.1:<port>" — set on all 4 proxy env vars
	// GHTokenFD is the fd number (as seen by the child bwrap process, e.g. 3
	// for exec.Cmd.ExtraFiles[0]) of a pipe whose contents are the GH_TOKEN
	// value; 0 means no token is forwarded. BuildArgs never sees the token's
	// actual value — only this fd number — so the sandbox package is
	// structurally unable to place a secret in bwrap's argv (issue #25; see
	// GHTokenSecretPath and WrapExecWithSecretEnv for how the value reaches
	// GH_TOKEN inside the sandbox without ever being an argv/env of bwrap
	// itself).
	GHTokenFD    int
	ExtraROBinds []string
	ExtraRWBinds []string
	// ShareNet mirrors AGY_RUN_SANDBOX_NET=host: bwrap gets --share-net and
	// shares the host network namespace instead of isolating it.
	ShareNet bool
	// SelfExe is agy-run's own executable path, ro-bound at the fixed
	// netbridge.NetBridgePath so the hidden bridge subcommand can run inside.
	SelfExe string
	// NetBridgeSocket is the host-side unix socket path of Proxy; only this
	// socket is bind-mounted into the sandbox.
	NetBridgeSocket string
}

// BuildArgs assembles the bwrap argv (everything before "-- <agy argv>") from
// the PoC-verified minimal layout (issue #11 "動作した bwrap 構成（最小）"):
//
//	--unshare-all --share-net
//	--ro-bind /usr /usr (+ /bin /lib /lib64 /sbin as --symlink or --ro-bind)
//	--proc /proc --dev /dev --tmpfs /tmp
//	--ro-bind /etc/ssl, --ro-bind-try resolv.conf/hosts/passwd/group/machine-id
//	--ro-bind-try /etc/localtime /etc/timezone   (中と外でタイムゾーンを揃える)
//	--ro-bind ~/.local ~/.local            (agy / agy-run binaries)
//	--bind ~/.gemini ~/.gemini              (auth / conversations / brain / slots, rw required)
//	--ro-bind <resolved symlink targets under ~/.gemini/config>
//	--bind <D-Bus socket>                    (filtered proxy socket, or full session socket with DBusProxySocket=="")
//	--ro-bind <cwd> <cwd> (or --bind with Dangerous) [+ git-worktree gitdir/commondir same mode] --chdir <cwd>
//	[--bind <cwd>/.unit/local <cwd>/.unit/local, only when !Dangerous and real dirs]
//	--clearenv --setenv HOME/PATH/XDG_RUNTIME_DIR/DBUS_SESSION_BUS_ADDRESS
//	--setenv HTTPS_PROXY/HTTP_PROXY/https_proxy/http_proxy <ProxyAddr>
//	--setenv TERM dumb
//	--perms 0600 --file <GHTokenFD> <GHTokenSecretPath>  (gh/git GitHub 認証用。fd無しなら渡さない)
func BuildArgs(opt Options) []string {
	var a []string
	add := func(s ...string) { a = append(a, s...) }

	add("--unshare-all")
	if opt.ShareNet {
		add("--share-net")
	}

	add("--ro-bind", "/usr", "/usr")
	for _, ln := range []string{"/bin", "/lib", "/lib64", "/sbin"} {
		info, err := os.Lstat(ln)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if real, everr := filepath.EvalSymlinks(ln); everr == nil {
				add("--symlink", real, ln)
				continue
			}
		}
		if info.IsDir() {
			add("--ro-bind", ln, ln)
		}
	}

	add("--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")

	if info, err := os.Stat("/etc/ssl"); err == nil && info.IsDir() {
		add("--ro-bind", "/etc/ssl", "/etc/ssl")
	}
	// /etc/localtime と /etc/timezone を入れないと sandbox の中だけ UTC になる。
	// --clearenv で TZ が落ちるうえ、ゾーン情報の実体 (/usr/share/zoneinfo) は bind
	// されているのにそれを指す /etc/localtime が無く、glibc も Node も UTC へ倒れる。
	// 中と外で時刻がずれると、sandbox で緑になったテストがホストで落ちる (issue #48)。
	for _, f := range []string{
		"/etc/resolv.conf", "/etc/hosts", "/etc/passwd", "/etc/group", "/etc/machine-id",
		"/etc/localtime", "/etc/timezone",
	} {
		add("--ro-bind-try", f, f)
	}

	addHomeBinds := func() {
		if opt.Home == "" {
			return
		}
		localDir := filepath.Join(opt.Home, ".local")
		if info, err := os.Stat(localDir); err == nil && info.IsDir() {
			add("--ro-bind", localDir, localDir)
		}

		geminiDir := filepath.Join(opt.Home, ".gemini")
		if info, err := os.Stat(geminiDir); err == nil && info.IsDir() {
			add("--bind", geminiDir, geminiDir)
		}

		for _, real := range geminiConfigROBinds(opt.Home) {
			add("--ro-bind", real, real)
		}
		if src, dst, ok := miseConfigROBind(opt.Home); ok {
			add("--ro-bind", src, dst)
		}
	}
	addHomeBinds()

	if opt.DBusProxySocket != "" {
		add("--bind", opt.DBusProxySocket, opt.DBusProxySocket)
	} else if sock := dbusSocketPath(opt.DBusAddress); sock != "" {
		add("--bind", sock, sock)
	}

	if opt.Cwd != "" {
		cwdFlag := "--ro-bind"
		if opt.Dangerous {
			cwdFlag = "--bind"
		}
		add(cwdFlag, opt.Cwd, opt.Cwd)
		for _, b := range resolveGitWorktreeBinds(opt.Cwd) {
			add(cwdFlag, b, b)
		}
		if !opt.Dangerous {
			if local := unitLocalDir(opt.Cwd); local != "" {
				add("--bind", local, local)
			}
		}
		for _, b := range worktreeLedgerROBinds(opt.Cwd, opt.Home) {
			add("--ro-bind", b[0], b[1])
		}
		// cwd が Home 自身または Home の祖先のとき、後段の cwd bind が
		// ~/.gemini（rw）や ~/.local / ~/.gemini/config（ro）を覆い隠す。
		// 認証・会話記録に必要な Home 配下の bind を cwd の後にもう一度重ねる。
		if opt.Home != "" && withinDir(opt.Cwd, opt.Home) {
			addHomeBinds()
		}
	}

	for _, p := range opt.ExtraROBinds {
		add("--ro-bind", p, p)
	}
	for _, p := range opt.ExtraRWBinds {
		add("--bind", p, p)
	}

	if opt.SelfExe != "" {
		add("--ro-bind", opt.SelfExe, netbridge.NetBridgePath)
	}
	if opt.NetBridgeSocket != "" {
		add("--bind", opt.NetBridgeSocket, opt.NetBridgeSocket)
	}

	if opt.GHTokenFD > 0 {
		// Writes the pipe's contents (the GH_TOKEN value) to a fresh,
		// mode-0600 *regular file* at GHTokenSecretPath inside the sandbox's
		// tmpfs. Only the fd *number* and the fixed dest path ever appear
		// here — never the token's value — so bwrap's own argv (visible via
		// /proc/<pid>/cmdline to any same-uid process) never carries the
		// secret (issue #25).
		//
		// --file (not --ro-bind-data) is required here: --ro-bind-data
		// creates a bind mount, and `rm -f` on a bind-mount point always
		// fails with EBUSY ("Device or resource busy") regardless of its
		// ro/rw mode — so WrapExecWithSecretEnv's one-shot `rm -f` would
		// silently fail (its trailing `;` swallows the error) and leave the
		// secret file readable for the sandboxed process's whole lifetime.
		// --file copies the fd's content into a genuine tmpfs file, which
		// `rm -f` can remove normally.
		add("--perms", "0600", "--file", strconv.Itoa(opt.GHTokenFD), GHTokenSecretPath)
	}

	if opt.Cwd != "" {
		add("--chdir", opt.Cwd)
	}

	add("--clearenv")
	setenv := func(k, v string) {
		if v != "" {
			add("--setenv", k, v)
		}
	}
	setenv("HOME", opt.Home)
	setenv("PATH", opt.PathEnv)
	setenv("XDG_RUNTIME_DIR", opt.XDGRuntimeDir)
	dbusEnv := opt.DBusAddress
	if opt.DBusProxySocket != "" {
		dbusEnv = "unix:path=" + opt.DBusProxySocket
	}
	setenv("DBUS_SESSION_BUS_ADDRESS", dbusEnv)
	setenv("HTTPS_PROXY", opt.ProxyAddr)
	setenv("HTTP_PROXY", opt.ProxyAddr)
	setenv("https_proxy", opt.ProxyAddr)
	setenv("http_proxy", opt.ProxyAddr)
	setenv("TERM", "dumb")
	if opt.SelfExe != "" || opt.NetBridgeSocket != "" {
		setenv(netbridge.BridgeEnableEnv, "1")
	}

	return a
}

// WrapExecWithSecretEnv builds a "/bin/sh -c ..." argv that, once inside the
// sandbox, reads secretPath (the regular file bwrap's --file wrote from the
// fd pipe — see GHTokenSecretPath), exports it as envVar, deletes the
// one-shot secret file, then exec's the original program (argv[0]) with the
// rest of argv, passed through the shell's positional parameters ("$0" "$@")
// so no shell-interpolation/injection of argv happens. The script text itself
// only ever contains secretPath/envVar (fixed, non-secret strings) — never a
// token value, since this function is never given one (issue #25).
//
// argv must be non-empty (argv[0] is the program to exec); an empty argv is
// returned unchanged since there is nothing to wrap.
func WrapExecWithSecretEnv(secretPath, envVar string, argv []string) []string {
	if len(argv) == 0 {
		return argv
	}
	script := fmt.Sprintf(`export %s="$(cat %s)"; rm -f %s; exec "$0" "$@"`, envVar, secretPath, secretPath)
	wrapped := append([]string{"/bin/sh", "-c", script}, argv...)
	return wrapped
}

// ParseBindList splits a colon-separated AGY_RUN_SANDBOX_RO_BINDS /
// AGY_RUN_SANDBOX_RW_BINDS value, silently dropping entries that do not exist
// on disk — a stale or typo'd extra-bind path must not abort the whole
// sandboxed run.
func ParseBindList(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ":") {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		out = append(out, p)
	}
	return out
}

// geminiConfigROBinds resolves the real (symlink-target) path of every entry
// directly under <home>/.gemini/config — agy-run's dotfiles-managed files
// such as skills.json and rules/ are symlinks into a dotfiles checkout that
// can live anywhere, so the sandbox must ro-bind the resolved target rather
// than the dangling symlink itself.
func geminiConfigROBinds(home string) []string {
	dir := filepath.Join(home, ".gemini", "config")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var binds []string
	for _, ent := range entries {
		real, everr := filepath.EvalSymlinks(filepath.Join(dir, ent.Name()))
		if everr != nil {
			continue
		}
		binds = append(binds, real)
	}
	sort.Strings(binds)
	return binds
}

// miseConfigROBind returns the read-only bind that exposes only
// <home>/.config/mise/config.toml to the sandbox. A symlink is resolved so its
// regular-file target is shown at the same config.toml path. Missing,
// directory, broken-symlink, or non-regular targets return ok=false. Nothing
// else under ~/.config is exposed and ~/.config itself is never bound.
func miseConfigROBind(home string) (src, dst string, ok bool) {
	if home == "" {
		return "", "", false
	}
	path := filepath.Join(home, ".config", "mise", "config.toml")
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", false
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		real, rerr := filepath.EvalSymlinks(path)
		if rerr != nil {
			return "", "", false
		}
		rinfo, serr := os.Stat(real)
		if serr != nil || !rinfo.Mode().IsRegular() {
			return "", "", false
		}
		return real, path, true
	case info.Mode().IsRegular():
		return path, path, true
	default:
		return "", "", false
	}
}

// worktreeLedgerROBinds returns the read-only {src, dst} binds that expose the
// worktree container's ledger and policy to the sandbox: <container>/.worktrees.json
// and <container>/.wt/ai-policy.md (resolved symlink target shown at the policy
// path). It only binds those two individual files — other .wt entries and
// sibling worktrees stay hidden. Returns nil when no ledger is found.
func worktreeLedgerROBinds(cwd, home string) [][2]string {
	if cwd == "" {
		return nil
	}
	cwd = filepath.Clean(cwd)
	if home != "" {
		home = filepath.Clean(home)
		if sameDir(cwd, home) {
			return nil
		}
	}
	container := findWorktreeContainer(cwd, home)
	if container == "" {
		return nil
	}
	ledger := filepath.Join(container, ".worktrees.json")
	info, err := os.Lstat(ledger)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	binds := [][2]string{{ledger, ledger}}

	policy := filepath.Join(container, ".wt", "ai-policy.md")
	if pinfo, perr := os.Lstat(policy); perr == nil && (pinfo.Mode().IsRegular() || pinfo.Mode()&os.ModeSymlink != 0) {
		real, rerr := filepath.EvalSymlinks(policy)
		if rerr == nil {
			// 実体は方針の文書（.md）に限る。別のファイル（鍵など）を指す symlink を
			// 置かれても、sandbox の中に見せない。
			if rinfo, serr := os.Stat(real); serr == nil && rinfo.Mode().IsRegular() && filepath.Ext(real) == ".md" {
				binds = append(binds, [2]string{real, policy})
			}
		}
	}
	return binds
}

// findWorktreeContainer walks upward from cwd's parent looking for the first
// directory holding a regular .worktrees.json file. It stops before examining
// Home (comparing by identity so a symlinked Home is still recognized), stops
// at world-writable directories (e.g. /tmp) so shared locations cannot inject a
// ledger, and stops at the filesystem root for cwds outside Home.
func findWorktreeContainer(cwd, home string) string {
	dir := filepath.Dir(cwd)
	for {
		if dir == string(filepath.Separator) {
			return ""
		}
		if home != "" && sameDir(dir, home) {
			return ""
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() && info.Mode().Perm()&0o002 != 0 {
			return ""
		}
		info, err := os.Lstat(filepath.Join(dir, ".worktrees.json"))
		if err == nil && info.Mode().IsRegular() && !insideGitTree(dir, home) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// insideGitTree reports whether dir, or any directory above it (up to Home),
// holds a .git entry. A real worktree container sits outside every repository,
// so a ledger found inside one was committed by that repository and must not
// decide what the sandbox can see.
func insideGitTree(dir, home string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir || (home != "" && sameDir(parent, home)) {
			return false
		}
		dir = parent
	}
}

// sameDir reports whether a and b refer to the same directory, resolving
// symlinks via os.SameFile so a symlinked Home still matches its real path.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// resolveGitWorktreeBinds returns the extra rw binds a git worktree cwd needs
// beyond the cwd bind itself: the worktree's gitdir (under
// <main-repo>/.git/worktrees/<name>) and the shared commondir it points back
// to. Both live outside cwd, so git cannot operate without them being bound
// too. Mirroring symphony's sandbox approach, a resolved path is only bound
// when it falls under cwd's parent directory (the worktree container) — a
// gitdir/commondir resolving somewhere unexpected (e.g. outside the
// container) is treated as "not a worktree we recognize" and skipped rather
// than blindly bound.
func resolveGitWorktreeBinds(cwd string) []string {
	gitPath := filepath.Join(cwd, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil || info.IsDir() {
		return nil // ordinary repo (.git is a dir), or no .git at all
	}
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return nil
	}
	const prefix = "gitdir: "
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, prefix) {
		return nil
	}
	gitdir := strings.TrimPrefix(line, prefix)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(cwd, gitdir)
	}
	gitdir = filepath.Clean(gitdir)

	container := filepath.Dir(cwd)
	var binds []string
	if withinDir(container, gitdir) {
		binds = append(binds, gitdir)
	}

	if cd, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
		common := strings.TrimSpace(string(cd))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitdir, common)
		}
		common = filepath.Clean(common)
		if withinDir(container, common) {
			binds = append(binds, common)
		}
	}
	return binds
}

// unitLocalDir returns <cwd>/.unit/local only when both .unit and .unit/local
// are real directories (not symlinks). It is the one writable exception under
// a read-only cwd, used by cw to keep conversation records.
func unitLocalDir(cwd string) string {
	unit := filepath.Join(cwd, ".unit")
	ui, err := os.Lstat(unit)
	if err != nil || ui.Mode()&os.ModeSymlink != 0 || !ui.IsDir() {
		return ""
	}
	local := filepath.Join(unit, "local")
	li, err := os.Lstat(local)
	if err != nil || li.Mode()&os.ModeSymlink != 0 || !li.IsDir() {
		return ""
	}
	return local
}

// withinDir reports whether target is base itself or lies under it.
func withinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// dbusSocketPath extracts the unix socket path from a
// DBUS_SESSION_BUS_ADDRESS value such as
// "unix:path=/run/user/1000/bus,guid=xxxx" (addresses may be ";"-separated;
// the first "unix:path=" entry wins). Returns "" when addr carries no usable
// unix socket path (empty, abstract socket, tcp: transport, etc.) — those
// cannot be bind-mounted and are left for --setenv to forward as-is.
func dbusSocketPath(addr string) string {
	for _, part := range strings.Split(addr, ";") {
		if !strings.HasPrefix(part, "unix:") {
			continue
		}
		for _, kv := range strings.Split(strings.TrimPrefix(part, "unix:"), ",") {
			if p, ok := strings.CutPrefix(kv, "path="); ok && p != "" {
				return p
			}
		}
	}
	return ""
}

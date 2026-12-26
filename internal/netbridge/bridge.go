package netbridge

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
)

// MaybeRun intercepts the hidden in-sandbox bridge subcommand before normal
// flag parsing. handled is true when this process was invoked as the hidden
// subcommand; code is the process exit code. Direct invocation outside the
// sandbox (missing fixed path or marker env) exits 2.
func MaybeRun(argv0 string, args []string) (handled bool, code int) {
	if len(args) == 0 || args[0] != HiddenCommand {
		return false, 0
	}
	if argv0 != NetBridgePath || os.Getenv(BridgeEnableEnv) != "1" {
		fmt.Fprintln(os.Stderr, "agy-run: internal bridge subcommand is only available inside the sandbox")
		return true, 2
	}
	return true, runBridge(args[1:])
}

type bridgeConfig struct {
	socketPath string
	allowLocal string
	mode       string // "isolated" or "host"
	childArgv  []string
}

func parseBridgeArgs(args []string) (bridgeConfig, error) {
	var cfg bridgeConfig
	i := 0
	haveSocket, haveAllow, haveMode := false, false, false
	for i < len(args) && args[i] != "--" {
		switch args[i] {
		case "--socket":
			if i+1 >= len(args) {
				return cfg, fmt.Errorf("--socket requires a value")
			}
			cfg.socketPath = args[i+1]
			haveSocket = true
			i += 2
		case "--allow-local":
			if i+1 >= len(args) {
				return cfg, fmt.Errorf("--allow-local requires a value")
			}
			cfg.allowLocal = args[i+1]
			haveAllow = true
			i += 2
		case "--mode":
			if i+1 >= len(args) {
				return cfg, fmt.Errorf("--mode requires a value")
			}
			cfg.mode = args[i+1]
			haveMode = true
			i += 2
		default:
			return cfg, fmt.Errorf("unknown bridge option %q", args[i])
		}
	}
	if !haveSocket || !haveAllow || !haveMode {
		return cfg, fmt.Errorf("missing required bridge option")
	}
	if cfg.socketPath == "" {
		return cfg, fmt.Errorf("empty socket path")
	}
	if cfg.mode != "isolated" && cfg.mode != "host" {
		return cfg, fmt.Errorf("invalid mode %q", cfg.mode)
	}
	if i >= len(args) || args[i] != "--" || i+1 >= len(args) {
		return cfg, fmt.Errorf("missing child command after --")
	}
	cfg.childArgv = args[i+1:]
	return cfg, nil
}

func runBridge(args []string) int {
	cfg, err := parseBridgeArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agy-run net-bridge: %v\n", err)
		return 1
	}
	rules, err := ParseAllowLocal(cfg.allowLocal)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agy-run net-bridge: %v\n", err)
		return 1
	}
	if fi, err := os.Lstat(cfg.socketPath); err != nil || fi.Mode()&os.ModeSocket == 0 {
		if err == nil {
			err = fmt.Errorf("not a socket")
		}
		fmt.Fprintf(os.Stderr, "agy-run net-bridge: proxy socket unavailable: %v\n", err)
		return 1
	}

	var listeners []net.Listener
	cleanupListeners := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	type allowedListener struct {
		ln     net.Listener
		target string
	}
	var allowedListeners []allowedListener

	if cfg.mode == "isolated" {
		// Bind allowed ports before the ephemeral proxy port so the kernel
		// cannot hand the same port to the proxy listener.
		for _, port := range AllowLocalPorts(rules) {
			ln, lerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if lerr != nil {
				cleanupListeners()
				fmt.Fprintf(os.Stderr, "agy-run net-bridge: listen allowed port %d: %v\n", port, lerr)
				return 1
			}
			listeners = append(listeners, ln)
			allowedListeners = append(allowedListeners, allowedListener{
				ln:     ln,
				target: fmt.Sprintf("127.0.0.1:%d", port),
			})
		}
	}
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cleanupListeners()
		fmt.Fprintf(os.Stderr, "agy-run net-bridge: listen proxy port: %v\n", err)
		return 1
	}
	listeners = append(listeners, proxyLn)
	for _, al := range allowedListeners {
		go serveTunnelViaConnect(al.ln, cfg.socketPath, al.target)
	}
	go serveRawTunnel(proxyLn, cfg.socketPath)

	proxyURL := "http://" + proxyLn.Addr().String()
	env := bridgeChildEnv(proxyURL, cfg.mode)

	cmd := exec.Command(cfg.childArgv[0], cfg.childArgv[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = env
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		signal.Stop(sigCh)
		cleanupListeners()
		fmt.Fprintf(os.Stderr, "agy-run net-bridge: start child: %v\n", err)
		return 1
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			case <-done:
				return
			}
		}
	}()
	waitErr := cmd.Wait()
	close(done)
	signal.Stop(sigCh)
	cleanupListeners()
	return waitExitCode(waitErr)
}

func bridgeChildEnv(proxyURL, mode string) []string {
	removeKeys := map[string]bool{
		"HTTP_PROXY":         true,
		"HTTPS_PROXY":        true,
		"http_proxy":         true,
		"https_proxy":        true,
		"NO_PROXY":           true,
		"no_proxy":           true,
		"NODE_USE_ENV_PROXY": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && removeKeys[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HTTP_PROXY="+proxyURL,
		"HTTPS_PROXY="+proxyURL,
		"http_proxy="+proxyURL,
		"https_proxy="+proxyURL,
	)
	if mode == "isolated" {
		env = append(env,
			"NO_PROXY="+NoProxyValue,
			"no_proxy="+NoProxyValue,
			"NODE_USE_ENV_PROXY=1",
		)
	}
	return env
}

func waitExitCode(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			if ws.Exited() {
				return ws.ExitStatus()
			}
		}
		if code := ee.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}

func serveRawTunnel(ln net.Listener, sockPath string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			uc, err := net.Dial("unix", sockPath)
			if err != nil {
				return
			}
			defer func() { _ = uc.Close() }()
			relayConns(c, uc, nil, nil)
		}()
	}
}

func serveTunnelViaConnect(ln net.Listener, sockPath, target string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			uc, err := net.Dial("unix", sockPath)
			if err != nil {
				return
			}
			defer func() { _ = uc.Close() }()
			if _, err := fmt.Fprintf(uc, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
				return
			}
			br := bufio.NewReader(uc)
			statusLine, err := br.ReadString('\n')
			if err != nil {
				return
			}
			headerLines := statusLine
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				headerLines += line
				if line == "\r\n" || line == "\n" {
					break
				}
			}
			if !strings.Contains(statusLine, " 200 ") {
				_, _ = io.WriteString(c, headerLines)
				_, _ = io.Copy(c, br)
				return
			}
			relayConns(c, uc, nil, br)
		}()
	}
}

// relayConns copies bytes in both directions. If serverReader is non-nil it is
// used as the source of the server->client direction (it wraps server and may
// hold bytes already buffered). targetReader may replace the client reader.
func relayConns(client, server net.Conn, clientReader io.Reader, serverReader io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)
	cr := clientReader
	if cr == nil {
		cr = client
	}
	sr := serverReader
	if sr == nil {
		sr = server
	}
	go func() {
		defer wg.Done()
		_, _ = io.Copy(server, cr)
		closeWrite(server)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, sr)
		closeWrite(client)
	}()
	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

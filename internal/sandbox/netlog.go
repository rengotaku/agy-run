package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// LogEntry is one recorded connection. Proxy writes exactly one JSON line per
// connection (CONNECT tunnel or plain-HTTP forward) to the shared log stream.
type LogEntry struct {
	TS        string  `json:"ts"`
	RunID     string  `json:"run_id,omitempty"`
	Method    string  `json:"method"`
	Host      string  `json:"host"`
	Port      int     `json:"port,omitempty"`
	BytesUp   int64   `json:"bytes_up"`
	BytesDown int64   `json:"bytes_down"`
	DurationS float64 `json:"duration_s"`
	Error     string  `json:"error,omitempty"`
}

// Proxy is a CONNECT-tunnel + plain-HTTP forward proxy that records what
// passed through. It never inspects payloads. When a policy is set it refuses
// targets on the host or a local/private network with 403 (issue #71); every
// other target is allowed. A dial failure is still logged (with the error field set)
// and reported to the client as a normal gateway error; it never blocks or
// crashes the sandboxed process. Proxy is safe for concurrent connections:
// every log line is written under a mutex as a single io.Writer.Write call so
// lines from parallel connections never interleave.
type Proxy struct {
	// RunID identifies the agy-run invocation that owns this proxy instance,
	// so lines from concurrent slots sharing one log file can be told apart.
	RunID string

	now func() time.Time

	mu  sync.Mutex
	out io.Writer

	ln net.Listener
	wg sync.WaitGroup

	connMu   sync.Mutex
	conns    map[net.Conn]struct{}
	stopping bool

	dialCtx    context.Context
	cancelDial context.CancelFunc

	dir      string
	socket   string
	lockFile *os.File
	policy   *TargetPolicy
	dialFn   func(ctx context.Context, network, addr string) (net.Conn, error)
	stopOnce sync.Once
	stopErr  error
}

// SetPolicy installs local-network filtering on the proxy. Call before
// StartUnix; a nil policy (the default / host-network mode) forwards all.
func (p *Proxy) SetPolicy(pol *TargetPolicy) {
	p.policy = pol
}

// NewProxy returns a Proxy that appends one JSON line per connection to out.
// out does not need to be safe for concurrent writers itself — Proxy
// serializes every write with its own mutex.
func NewProxy(runID string, out io.Writer) *Proxy {
	ctx, cancel := context.WithCancel(context.Background())
	return &Proxy{RunID: runID, out: out, now: time.Now, dialCtx: ctx, cancelDial: cancel}
}

// OpenLogFile opens (creating parent dirs and the file as needed) the shared
// net-access.jsonl log in append mode, so every sandboxed run — across
// concurrency slots — writes to the same stream (all runs unify into one
// file, per issue #11).
func OpenLogFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
}

// StartUnix listens on a private unix socket in a fresh 0700 directory (same
// placement/lock/cleanup scheme as the D-Bus proxy) and begins serving in the
// background. It returns the socket path to bind into the sandbox; the
// in-sandbox bridge connects to it.
func (p *Proxy) StartUnix() (socket string, err error) {
	cleanupStaleProxyDirs(netProxyDirPrefix)
	dir, sock, err := createProxyDir(netProxyDirPrefix, "net")
	if err != nil {
		return "", err
	}
	lockFile, err := lockProxyDir(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		releaseProxyDir(lockFile, dir)
		return "", err
	}
	_ = os.Chmod(sock, 0o600)
	p.dir = dir
	p.socket = sock
	p.lockFile = lockFile
	p.ln = ln
	p.wg.Add(1)
	go p.serve()
	return sock, nil
}

// Stop closes the listener and waits up to 2 seconds for in-flight
// connections to finish and write their log lines. If any are still open
// after that, it closes every remaining connection on both sides (and cancels
// any dial still in progress), waits for their log lines to be written, and
// removes the private socket directory. It never waits indefinitely.
func (p *Proxy) Stop() error {
	p.stopOnce.Do(func() {
		if p.ln == nil {
			return
		}
		err := p.ln.Close()

		done := make(chan struct{})
		go func() {
			p.wg.Wait()
			close(done)
		}()

		timer := time.NewTimer(2 * time.Second)
		select {
		case <-done:
			p.cancelDial()
			p.stopErr = err
		case <-timer.C:
			p.connMu.Lock()
			p.stopping = true
			open := make([]net.Conn, 0, len(p.conns))
			for c := range p.conns {
				open = append(open, c)
			}
			p.connMu.Unlock()

			p.cancelDial()
			for _, c := range open {
				_ = c.Close()
			}
			<-done
			p.stopErr = err
		}
		timer.Stop()
		releaseProxyDir(p.lockFile, p.dir)
		p.lockFile = nil
		p.dir = ""
	})
	return p.stopErr
}

// trackConn records an open connection so Stop can forcibly close it if it
// outlives the grace period. It returns false when Stop has already started
// force-closing connections; the caller should close c and return.
func (p *Proxy) trackConn(c net.Conn) bool {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	if p.stopping {
		return false
	}
	if p.conns == nil {
		p.conns = make(map[net.Conn]struct{})
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *Proxy) untrackConn(c net.Conn) {
	p.connMu.Lock()
	delete(p.conns, c)
	p.connMu.Unlock()
}

func (p *Proxy) dial(target string) (net.Conn, error) {
	if p.dialFn != nil {
		return p.dialFn(p.dialCtx, "tcp", target)
	}
	return (&net.Dialer{}).DialContext(p.dialCtx, "tcp", target)
}

func (p *Proxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return // listener closed (Stop) or a fatal accept error; stop serving either way
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.handleConn(c)
		}()
	}
}

func (p *Proxy) handleConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	if !p.trackConn(c) {
		return
	}
	defer p.untrackConn(c)
	start := p.now()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return // not a well-formed HTTP request; nothing to forward or log
	}
	if req.Method == http.MethodConnect {
		p.handleConnect(c, br, req, start)
		return
	}
	p.handleForward(c, req, start)
}

type blockedTarget struct {
	Target string
	IP     string
	Reason string
}

func (b *blockedTarget) logError() string {
	return fmt.Sprintf("blocked_local: %s -> %s (%s)", b.Target, b.IP, b.Reason)
}

func (b *blockedTarget) body() string {
	return fmt.Sprintf(
		"blocked by agy-run sandbox: %s resolves to %s (%s).\n"+
			"To allow it, set AGY_RUN_SANDBOX_ALLOW_LOCAL, for example:\n"+
			"  AGY_RUN_SANDBOX_ALLOW_LOCAL=%s   (this PC's localhost/own addresses, this port only)\n"+
			"  AGY_RUN_SANDBOX_ALLOW_LOCAL=<host>:<port>   (a specific host name or address and port)\n",
		b.Target, b.IP, b.Reason, portOfTarget(b.Target))
}

func portOfTarget(target string) string {
	_, p := splitHostPort(target)
	if p == 0 {
		return "<port>"
	}
	return strconv.Itoa(p)
}

func writeHTTPError(c net.Conn, status, body string) {
	_, _ = fmt.Fprintf(c, "HTTP/1.1 %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, len(body), body)
}

// decideDial applies the local-network policy (if any) and returns the
// numeric addresses to dial in order. The second result is non-nil when the
// target was blocked and an HTTP 403 must be returned.
func (p *Proxy) decideDial(host string, port int, fallbackTarget string) ([]string, *blockedTarget, error) {
	if p.policy == nil {
		return []string{fallbackTarget}, nil, nil
	}
	dec, err := p.policy.Decide(p.dialCtx, host, port)
	if err != nil {
		return nil, nil, err
	}
	if dec.Blocked {
		return nil, &blockedTarget{Target: dec.BlockedTarget, IP: dec.BlockedIP, Reason: dec.Reason}, nil
	}
	if len(dec.DialAddrs) > 0 {
		return dec.DialAddrs, nil, nil
	}
	if dec.DialAddr != "" {
		return []string{dec.DialAddr}, nil, nil
	}
	return nil, nil, fmt.Errorf("no dial address for %s", host)
}

// dialAny tries every allowed resolved address in order until one connects.
func (p *Proxy) dialAny(targets []string) (net.Conn, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("no dial address")
	}
	var lastErr error
	for _, target := range targets {
		dst, err := p.dial(target)
		if err == nil {
			return dst, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// handleConnect implements the HTTPS tunnel path: dial the target once,
// answer "200 Connection Established", then relay bytes verbatim in both
// directions (the whole point of CONNECT is that the proxy never looks
// inside the encrypted stream).
func (p *Proxy) handleConnect(c net.Conn, br *bufio.Reader, req *http.Request, start time.Time) {
	target := req.Host
	if target == "" {
		target = req.URL.Host
	}
	host, port := splitHostPort(target)

	dialTargets, blocked, derr := p.decideDial(host, port, target)
	if blocked != nil {
		writeHTTPError(c, "403 Forbidden", blocked.body())
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: blocked.logError()}, start)
		return
	}
	if derr != nil {
		_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: derr.Error()}, start)
		return
	}
	dst, err := p.dialAny(dialTargets)
	if err != nil {
		_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: err.Error()}, start)
		return
	}
	if !p.trackConn(dst) {
		_ = dst.Close()
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: "proxy stopped"}, start)
		return
	}
	defer p.untrackConn(dst)
	defer func() { _ = dst.Close() }()

	if _, werr := c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); werr != nil {
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: werr.Error()}, start)
		return
	}

	up, down := relay(br, c, dst)
	p.log(LogEntry{Method: req.Method, Host: host, Port: port, BytesUp: up, BytesDown: down}, start)
}

// handleForward implements the plain-HTTP path: the client sends a full
// absolute-URI request line directly to us (standard forward-proxy
// protocol), we dial the target and re-issue an origin-form request, then
// copy the response back untouched.
func (p *Proxy) handleForward(c net.Conn, req *http.Request, start time.Time) {
	host := req.URL.Hostname()
	if host == "" {
		host = req.Host
	}
	portStr := req.URL.Port()
	if portStr == "" {
		portStr = "80"
	}
	target := net.JoinHostPort(host, portStr)
	_, port := splitHostPort(target)

	dialTargets, blocked, derr := p.decideDial(host, port, target)
	if blocked != nil {
		writeHTTPError(c, "403 Forbidden", blocked.body())
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: blocked.logError()}, start)
		return
	}
	if derr != nil {
		_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: derr.Error()}, start)
		return
	}
	dst, err := p.dialAny(dialTargets)
	if err != nil {
		_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: err.Error()}, start)
		return
	}
	if !p.trackConn(dst) {
		_ = dst.Close()
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, Error: "proxy stopped"}, start)
		return
	}
	defer p.untrackConn(dst)
	defer func() { _ = dst.Close() }()

	// RequestURI must be cleared before Write reuses this Request as an
	// outbound one; Write then reconstructs an origin-form request line
	// ("GET /path HTTP/1.1") from req.URL/req.Host, which is what an origin
	// server expects (it is not itself a proxy).
	req.RequestURI = ""
	req.Close = true
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")

	up := &countWriter{w: dst}
	if werr := req.Write(up); werr != nil {
		p.log(LogEntry{Method: req.Method, Host: host, Port: port, BytesUp: up.n, Error: werr.Error()}, start)
		return
	}
	down, _ := io.Copy(c, dst)
	p.log(LogEntry{Method: req.Method, Host: host, Port: port, BytesUp: up.n, BytesDown: down}, start)
}

// relay copies bytes bidirectionally between the client (br wraps c so any
// bytes already buffered from reading the CONNECT request are not dropped)
// and dst, half-closing each side's write end on EOF so the other direction
// can still drain before the whole connection tears down. It returns bytes
// sent to dst (up) and bytes returned to the client (down).
func relay(br *bufio.Reader, c net.Conn, dst net.Conn) (up, down int64) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		up, _ = io.Copy(dst, br)
		closeWrite(dst)
	}()
	go func() {
		defer wg.Done()
		down, _ = io.Copy(c, dst)
		closeWrite(c)
	}()
	wg.Wait()
	return
}

// closeWrite half-closes the write side of a TCP or unix connection so the
// peer sees EOF without the read side being torn down too. Other conns are
// left alone; the caller's deferred Close() still reclaims them.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// countWriter wraps an io.Writer to count bytes written, so handleForward can
// report bytes_up without a second buffering pass.
type countWriter struct {
	w io.Writer
	n int64
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

// splitHostPort splits "host:port" into host and a numeric port (0 if the
// input has no valid port, e.g. it was already bare).
func splitHostPort(target string) (string, int) {
	h, p, err := net.SplitHostPort(target)
	if err != nil {
		return target, 0
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

// log finalizes and writes one LogEntry as a single JSON line: ts/run_id/
// duration are filled in here so every call site only supplies what it knows
// (method/host/port/bytes/error). The whole marshalled line is written with
// exactly one Write call under p.mu, so concurrent connections sharing one
// output stream never interleave partial lines.
func (p *Proxy) log(e LogEntry, start time.Time) {
	e.TS = start.Format(time.RFC3339)
	e.RunID = p.RunID
	e.DurationS = p.now().Sub(start).Seconds()

	b, err := json.Marshal(e)
	if err != nil {
		return // impossible for this shape, but never let logging crash the run
	}
	b = append(b, '\n')

	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = p.out.Write(b)
}

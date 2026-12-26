package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestProxy(t *testing.T, runID string, out io.Writer) (*Proxy, string) {
	t.Helper()
	p := NewProxy(runID, out)
	addr, err := p.StartUnix()
	if err != nil {
		t.Fatalf("StartUnix: %v", err)
	}
	return p, addr
}

func proxyClient(t *testing.T, addr string, insecure bool) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse("http://agy-run-proxy")
	if err != nil {
		t.Fatalf("parse proxy addr: %v", err)
	}
	// DisableKeepAlives: our minimal proxy logs a connection once it closes
	// (one JSONL line per connection, matching a real bwrap sandbox where
	// the connection ends when agy's process exits). A keep-alive client
	// would leave the connection idle-open forever and the test would hang
	// waiting for Proxy.Stop() to observe EOF, so tests force each request
	// onto its own short-lived connection.
	tr := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		},
		DisableKeepAlives: true,
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only self-signed backend
	}
	return &http.Client{Transport: tr}
}

func TestProxyForwardsPlainHTTPAndLogs(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-plain"))
	}))
	defer backend.Close()

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-plain", &logBuf)

	client := proxyClient(t, addr, false)
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("GET via proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello-plain" {
		t.Fatalf("body = %q, want hello-plain", body)
	}

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %s", len(lines), logBuf.String())
	}
	if lines[0].Method != http.MethodGet {
		t.Errorf("method = %q, want GET", lines[0].Method)
	}
	if lines[0].RunID != "run-plain" {
		t.Errorf("run_id = %q, want run-plain", lines[0].RunID)
	}
	if lines[0].BytesDown == 0 {
		t.Errorf("bytes_down = 0, want > 0")
	}
	if lines[0].TS == "" {
		t.Errorf("ts is empty")
	}
}

func TestProxyTunnelsHTTPSAndLogs(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-tls"))
	}))
	defer backend.Close()

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-tls", &logBuf)

	client := proxyClient(t, addr, true)
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("GET via proxy (CONNECT): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello-tls" {
		t.Fatalf("body = %q, want hello-tls", body)
	}

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %s", len(lines), logBuf.String())
	}
	e := lines[0]
	if e.Method != http.MethodConnect {
		t.Errorf("method = %q, want CONNECT", e.Method)
	}
	wantHost, wantPortStr, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "https://"))
	if err != nil {
		t.Fatalf("split backend host:port: %v", err)
	}
	if e.Host != wantHost {
		t.Errorf("host = %q, want %q", e.Host, wantHost)
	}
	if fmt.Sprint(e.Port) != wantPortStr {
		t.Errorf("port = %d, want %s", e.Port, wantPortStr)
	}
	if e.BytesUp == 0 || e.BytesDown == 0 {
		t.Errorf("bytes_up/down = %d/%d, want both > 0", e.BytesUp, e.BytesDown)
	}
}

// TestProxyConcurrentConnectionsProduceValidJSONLines exercises the
// acceptance criterion that parallel slots sharing one net-access.jsonl never
// corrupt each other's lines (mutex-protected single Write per connection).
func TestProxyConcurrentConnectionsProduceValidJSONLines(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-concurrent", &logBuf)
	client := proxyClient(t, addr, false)

	const n = 20
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			resp, err := client.Get(backend.URL)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != n {
		t.Fatalf("want %d log lines, got %d", n, len(lines))
	}
}

// TestProxyLogsDialErrorWithoutBlocking exercises the "connect refused"
// path: the proxy must answer 502 and still log a well-formed line with the
// error recorded, never blocking or crashing (the whole point of a
// non-blocking, non-filtering proxy).
func TestProxyLogsDialErrorWithoutBlocking(t *testing.T) {
	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-dialerr", &logBuf)

	conn, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	// Port 1 is not something anything listens on; the connection should be
	// refused immediately, deterministically, without touching the network.
	if _, err := fmt.Fprintf(conn, "CONNECT 127.0.0.1:1 HTTP/1.1\r\nHost: 127.0.0.1:1\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}
	_ = conn.Close()

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %s", len(lines), logBuf.String())
	}
	if lines[0].Error == "" {
		t.Errorf("expected error field to be set on dial failure")
	}
}

func TestOpenLogFileAppendsAcrossOpens(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/nested/net-access.jsonl"

	f1, err := OpenLogFile(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if _, err := f1.WriteString("line1\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := f1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	f2, err := OpenLogFile(path)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	if _, err := f2.WriteString("line2\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := f2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "line1\nline2\n" {
		t.Errorf("content = %q, want both lines appended", data)
	}
}

func stopProxyWithin(t *testing.T, p *Proxy, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.Stop() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("Stop did not return within %v", d)
		return nil
	}
}

func TestProxyForwardToKeepAliveServerDoesNotBlockStop(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("keepalive-body"))
	}))
	t.Cleanup(func() {
		backend.CloseClientConnections()
		backend.Close()
	})

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-keepalive", &logBuf)

	proxyURL, err := url.Parse("http://agy-run-proxy")
	if err != nil {
		t.Fatalf("parse proxy addr: %v", err)
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}

	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("GET via proxy: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "keepalive-body" {
		t.Fatalf("body = %q, want keepalive-body", body)
	}

	if err := stopProxyWithin(t, p, time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %s", len(lines), logBuf.String())
	}
}

func TestProxyStopIsBoundedWithOpenTunnel(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := backend.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	t.Cleanup(func() {
		_ = backend.Close()
	})

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-tunnel-stop", &logBuf)

	conn, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	target := backend.Addr().String()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read CONNECT status: %v", err)
	}
	if !strings.Contains(status, "200") {
		t.Fatalf("CONNECT status = %q, want 200", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read CONNECT headers: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	var backendConn net.Conn
	select {
	case backendConn = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("backend did not receive the tunnel connection")
	}
	t.Cleanup(func() { _ = backendConn.Close() })

	// Leave both sides open (no writes, no closes) and call Stop.
	if err := stopProxyWithin(t, p, 4*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	lines := jsonLines(t, logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %s", len(lines), logBuf.String())
	}
}

func TestProxyStopIsBoundedWhenServerIgnoresClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen raw server: %v", err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() {
		close(hold)
		_ = ln.Close()
	})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		br := bufio.NewReader(c)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" || line == "\n" {
				break
			}
		}
		// Deliberately ignore Connection: close and keep the socket open.
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\nhello-server")
		<-hold
	}()

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-ignore-close", &logBuf)
	client := proxyClient(t, addr, false)

	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET via proxy: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "hello-server" {
		t.Fatalf("body = %q, want hello-server", body)
	}

	if err := stopProxyWithin(t, p, 4*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProxyStopWaitsForInFlightResponse(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte("slow-response-body"))
	}))
	defer backend.Close()

	var logBuf bytes.Buffer
	p, addr := newTestProxy(t, "run-inflight", &logBuf)
	client := proxyClient(t, addr, false)

	type result struct {
		body string
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := client.Get(backend.URL)
		if err != nil {
			res <- result{err: err}
			return
		}
		b, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			res <- result{err: rerr}
			return
		}
		res <- result{body: string(b)}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach backend")
	}

	if err := stopProxyWithin(t, p, 4*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	select {
	case r := <-res:
		if r.err != nil {
			t.Fatalf("GET: %v", r.err)
		}
		if r.body != "slow-response-body" {
			t.Fatalf("body = %q, want slow-response-body", r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not receive the full response")
	}
}

func jsonLines(t *testing.T, s string) []LogEntry {
	t.Helper()
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []LogEntry
	for _, ln := range strings.Split(s, "\n") {
		var e LogEntry
		if err := json.Unmarshal([]byte(ln), &e); err != nil {
			t.Fatalf("corrupt json line %q: %v", ln, err)
		}
		out = append(out, e)
	}
	return out
}

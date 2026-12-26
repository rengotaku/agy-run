package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rengotaku/agy-run/internal/netbridge"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", s, err)
	}
	return n
}

func policyWithLocal(t *testing.T, ips []string, cidrs []string) *TargetPolicy {
	t.Helper()
	var addrIPs []net.IP
	for _, s := range ips {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("bad IP %q", s)
		}
		addrIPs = append(addrIPs, ip)
	}
	var nets []*net.IPNet
	for _, c := range cidrs {
		nets = append(nets, mustCIDR(t, c))
	}
	pol := NewTargetPolicy(nil)
	pol.Lookup = func(ctx context.Context, host string) ([]net.IP, error) {
		return nil, fmt.Errorf("unexpected DNS lookup for %q", host)
	}
	pol.LocalAddrs = func() (LocalAddresses, error) {
		return LocalAddresses{IPs: addrIPs, Nets: nets}, nil
	}
	return pol
}

// T5: 5 の各範囲について境界の内と外、IPv4 埋め込み IPv6、差し替えた自分の
// インターフェースのアドレスとサブネットを判定する。
func TestNetIsolationJudgementTable(t *testing.T) {
	cases := []struct {
		name    string
		ip      string
		blocked bool
	}{
		// ループバック
		{"loopback 127.0.0.1", "127.0.0.1", true},
		{"loopback 127.255.255.255", "127.255.255.255", true},
		{"loopback outside 128.0.0.0", "128.0.0.0", false},
		// 未指定 0.0.0.0/8 と ::
		{"unspecified 0.0.0.0", "0.0.0.0", true},
		{"unspecified 0.255.255.255", "0.255.255.255", true},
		{"unspecified outside 1.0.0.0", "1.0.0.0", false},
		{"unspecified ::", "::", true},
		// 私設 RFC1918
		{"private 10.0.0.0", "10.0.0.0", true},
		{"private 10.255.255.255", "10.255.255.255", true},
		{"private outside 9.255.255.255", "9.255.255.255", false},
		{"private outside 11.0.0.0", "11.0.0.0", false},
		{"private 172.16.0.0", "172.16.0.0", true},
		{"private 172.31.255.255", "172.31.255.255", true},
		{"private outside 172.15.255.255", "172.15.255.255", false},
		{"private outside 172.32.0.0", "172.32.0.0", false},
		{"private 192.168.0.0", "192.168.0.0", true},
		{"private 192.168.255.255", "192.168.255.255", true},
		{"private outside 192.167.255.255", "192.167.255.255", false},
		{"private outside 192.169.0.0", "192.169.0.0", false},
		// 100.64.0.0/10
		{"cgnat outside 100.63.255.255", "100.63.255.255", false},
		{"cgnat 100.64.0.0", "100.64.0.0", true},
		{"cgnat 100.127.255.255", "100.127.255.255", true},
		{"cgnat outside 100.128.0.0", "100.128.0.0", false},
		// リンクローカル
		{"linklocal 169.254.0.1", "169.254.0.1", true},
		{"linklocal 169.254.255.254", "169.254.255.254", true},
		{"linklocal outside 169.253.255.255", "169.253.255.255", false},
		{"linklocal outside 169.255.0.0", "169.255.0.0", false},
		// マルチキャスト
		{"multicast 224.0.0.1", "224.0.0.1", true},
		{"multicast 239.255.255.255", "239.255.255.255", true},
		{"multicast outside 223.255.255.255", "223.255.255.255", false},
		// IPv6
		{"loopback ::1", "::1", true},
		{"private fc00::1", "fc00::1", true},
		{"private fdff::1", "fdff::1", true},
		{"private outside 2001:4860:4860::8888", "2001:4860:4860::8888", false},
		{"linklocal fe80::1", "fe80::1", true},
		{"linklocal febf::1", "febf::1", true},
		{"multicast ff02::1", "ff02::1", true},
		// IPv4 埋め込み IPv6
		{"mapped loopback ::ffff:127.0.0.1", "::ffff:127.0.0.1", true},
		{"mapped public ::ffff:8.8.8.8", "::ffff:8.8.8.8", false},
		{"nat64 loopback 64:ff9b::7f00:1", "64:ff9b::7f00:1", true},
		{"nat64 private 64:ff9b::a00:1", "64:ff9b::a00:1", true},
		{"nat64 public 64:ff9b::808:808", "64:ff9b::808:808", false},
	}

	pol := policyWithLocal(t, nil, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := pol.Decide(context.Background(), tc.ip, 80)
			if err != nil {
				t.Fatalf("Decide(%s): %v", tc.ip, err)
			}
			if dec.Blocked != tc.blocked {
				t.Fatalf("Decide(%s).Blocked = %v, want %v (reason=%q)", tc.ip, dec.Blocked, tc.blocked, dec.Reason)
			}
			if !tc.blocked && dec.DialAddr == "" {
				t.Errorf("Decide(%s) allowed but DialAddr empty", tc.ip)
			}
		})
	}

	t.Run("own interface and same subnet", func(t *testing.T) {
		lf := policyWithLocal(t,
			[]string{"198.51.100.7", "2001:db8:aaaa::5"},
			[]string{"198.51.100.0/24", "2001:db8:aaaa::/64"},
		)
		sub := []struct {
			ip      string
			blocked bool
		}{
			{"198.51.100.7", true},
			{"198.51.100.1", true},
			{"198.51.100.254", true},
			{"198.51.101.1", false},
			{"2001:db8:aaaa::5", true},
			{"2001:db8:aaaa::99", true},
			{"2001:db8:aaab::1", false},
		}
		for _, tc := range sub {
			dec, err := lf.Decide(context.Background(), tc.ip, 80)
			if err != nil {
				t.Fatalf("Decide(%s): %v", tc.ip, err)
			}
			if dec.Blocked != tc.blocked {
				t.Errorf("Decide(%s).Blocked = %v, want %v (reason=%q)", tc.ip, dec.Blocked, tc.blocked, dec.Reason)
			}
		}
	})

	t.Run("interfaces unavailable fails closed", func(t *testing.T) {
		pol := NewTargetPolicy(nil)
		pol.Lookup = func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("198.51.100.7")}, nil
		}
		pol.LocalAddrs = func() (LocalAddresses, error) {
			return LocalAddresses{}, errors.New("no interfaces")
		}
		dec, err := pol.Decide(context.Background(), "example.com", 80)
		if err != nil {
			t.Fatalf("Decide: %v", err)
		}
		if !dec.Blocked {
			t.Fatalf("Decide must block when interfaces cannot be listed")
		}
		if !strings.Contains(dec.Reason, "interface") {
			t.Errorf("reason = %q, want interface related", dec.Reason)
		}
	})
}

func proxyRawRequest(t *testing.T, sock, raw string) string {
	t.Helper()
	c, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy unix: %v", err)
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read response: %v", err)
	}
	return string(b)
}

// T6: 名前解決は 1 回だけで、判定したアドレスそのものにつなぐ。公開と私設が
// 混ざった答えでは、断るものを除いて公開のほうだけにつなぐ。
func TestNetIsolationNameResolvedOnceAndDialledByAddress(t *testing.T) {
	cases := []struct {
		name     string
		answers1 []string
		answers2 []string
		wantDial string
	}{
		{
			name:     "second answer would be loopback",
			answers1: []string{"203.0.113.10"},
			answers2: []string{"127.0.0.1"},
			wantDial: "203.0.113.10:80",
		},
		{
			name:     "private then public",
			answers1: []string{"10.0.0.1", "203.0.113.10"},
			answers2: []string{"127.0.0.1"},
			wantDial: "203.0.113.10:80",
		},
		{
			name:     "public then private",
			answers1: []string{"203.0.113.10", "10.0.0.1"},
			answers2: []string{"127.0.0.1"},
			wantDial: "203.0.113.10:80",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProxy("run-resolve", io.Discard)
			lookups := 0
			pol := NewTargetPolicy(nil)
			pol.Lookup = func(ctx context.Context, host string) ([]net.IP, error) {
				lookups++
				raw := tc.answers1
				if lookups > 1 {
					raw = tc.answers2
				}
				var out []net.IP
				for _, s := range raw {
					out = append(out, net.ParseIP(s))
				}
				return out, nil
			}
			pol.LocalAddrs = func() (LocalAddresses, error) { return LocalAddresses{}, nil }
			p.SetPolicy(pol)

			var dialed []string
			p.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialed = append(dialed, addr)
				return nil, errors.New("test dial stop")
			}
			sock, err := p.StartUnix()
			if err != nil {
				t.Fatalf("StartUnix: %v", err)
			}
			defer func() { _ = p.Stop() }()

			raw := "GET http://rebind.example:80/ HTTP/1.1\r\nHost: rebind.example:80\r\nConnection: close\r\n\r\n"
			resp := proxyRawRequest(t, sock, raw)
			if !strings.Contains(resp, "502") {
				t.Errorf("response = %q, want 502 after test dial failure", resp)
			}
			if lookups != 1 {
				t.Errorf("DNS lookups = %d, want 1", lookups)
			}
			if len(dialed) != 1 || dialed[0] != tc.wantDial {
				t.Errorf("dialed = %v, want [%s]", dialed, tc.wantDial)
			}
		})
	}

	t.Run("all answers blocked never dials", func(t *testing.T) {
		p := NewProxy("run-resolve-blocked", io.Discard)
		pol := NewTargetPolicy(nil)
		pol.Lookup = func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.0.0.1")}, nil
		}
		pol.LocalAddrs = func() (LocalAddresses, error) { return LocalAddresses{}, nil }
		p.SetPolicy(pol)
		dialed := 0
		p.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed++
			return nil, errors.New("must not dial")
		}
		sock, err := p.StartUnix()
		if err != nil {
			t.Fatalf("StartUnix: %v", err)
		}
		defer func() { _ = p.Stop() }()
		resp := proxyRawRequest(t, sock, "GET http://blocked.example:80/ HTTP/1.1\r\nHost: blocked.example:80\r\nConnection: close\r\n\r\n")
		if !strings.Contains(resp, "403") {
			t.Errorf("response = %q, want 403", resp)
		}
		if dialed != 0 {
			t.Errorf("dial called %d times, want 0", dialed)
		}
	})
}

// 複数の許可済みアドレスが返ったときは、先頭の接続失敗で残りへフォールバックする。
func TestNetIsolationDialFallsBackAcrossAllowedAddresses(t *testing.T) {
	p := NewProxy("run-fallback", io.Discard)
	pol := NewTargetPolicy(nil)
	pol.Lookup = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("203.0.113.10"), net.ParseIP("203.0.113.11")}, nil
	}
	pol.LocalAddrs = func() (LocalAddresses, error) { return LocalAddresses{}, nil }
	p.SetPolicy(pol)
	var dialed []string
	p.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("dial refused")
	}
	sock, err := p.StartUnix()
	if err != nil {
		t.Fatalf("StartUnix: %v", err)
	}
	defer func() { _ = p.Stop() }()
	resp := proxyRawRequest(t, sock, "GET http://multi.example:80/ HTTP/1.1\r\nHost: multi.example:80\r\nConnection: close\r\n\r\n")
	if !strings.Contains(resp, "502") {
		t.Errorf("response = %q, want 502", resp)
	}
	want := []string{"203.0.113.10:80", "203.0.113.11:80"}
	if strings.Join(dialed, ",") != strings.Join(want, ",") {
		t.Errorf("dialed = %v, want %v", dialed, want)
	}
}

// T7: 許可の読み取りの正しい例と読めない値。
func TestNetIsolationAllowLocalParsing(t *testing.T) {
	t.Run("valid values", func(t *testing.T) {
		rules, err := netbridge.ParseAllowLocal(" 8080 , , printer.lan:80 , 192.168.1.5:80 , [fd00::1]:80 , Printer.LAN:443 ,")
		if err != nil {
			t.Fatalf("ParseAllowLocal: %v", err)
		}
		if len(rules) != 5 {
			t.Fatalf("len(rules) = %d, want 5: %+v", len(rules), rules)
		}
		if rules[0].Port != 8080 || rules[0].Host != "" {
			t.Errorf("rule[0] = %+v, want port-only 8080", rules[0])
		}
		if rules[1].Port != 80 || rules[1].Host != "printer.lan" {
			t.Errorf("rule[1] = %+v, want printer.lan:80 lower-cased", rules[1])
		}
		if rules[2].Port != 80 || rules[2].IP == nil || !rules[2].IP.Equal(net.ParseIP("192.168.1.5")) {
			t.Errorf("rule[2] = %+v, want IP 192.168.1.5:80", rules[2])
		}
		if rules[3].Port != 80 || rules[3].IP == nil || !rules[3].IP.Equal(net.ParseIP("fd00::1")) {
			t.Errorf("rule[3] = %+v, want [fd00::1]:80", rules[3])
		}
		if rules[4].Host != "printer.lan" || rules[4].Port != 443 {
			t.Errorf("rule[4] = %+v, want printer.lan:443", rules[4])
		}
		if ports := netbridge.AllowLocalPorts(rules); len(ports) != 1 || ports[0] != 8080 {
			t.Errorf("AllowLocalPorts = %v, want [8080]", ports)
		}
	})

	for _, bad := range []string{"0", "65536", "abc", ":80", "http://x:80", "*", "*:80", "a:b:80"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			rules, err := netbridge.ParseAllowLocal(bad)
			if err == nil {
				t.Fatalf("ParseAllowLocal(%q) = %+v, want error", bad, rules)
			}
			var inv *netbridge.InvalidAllowLocalError
			if !errors.As(err, &inv) {
				t.Fatalf("error type = %T, want *InvalidAllowLocalError: %v", err, err)
			}
			if inv.Value != bad {
				t.Errorf("InvalidAllowLocalError.Value = %q, want %q", inv.Value, bad)
			}
		})
	}
}

// T8: #70 の中継の停止が無期限に待たない性質が、unix ソケットでも成り立つ。
func TestNetIsolationStopBoundedUnix(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	t.Setenv("TMPDIR", base)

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
	t.Cleanup(func() { _ = backend.Close() })

	var logBuf bytes.Buffer
	p := NewProxy("run-net-stop", &logBuf)
	sock, err := p.StartUnix()
	if err != nil {
		t.Fatalf("StartUnix: %v", err)
	}
	if len(sock) > 107 {
		t.Errorf("socket path length = %d, want <= 107", len(sock))
	}
	if fi, err := os.Stat(sock); err != nil {
		t.Fatalf("unix socket missing: %v", err)
	} else if fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("listener path %s is not a socket (mode=%v)", sock, fi.Mode())
	}

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial unix proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	target := backend.Addr().String()
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(c)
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
		t.Fatal("backend did not receive tunnel connection")
	}
	t.Cleanup(func() { _ = backendConn.Close() })

	if err := stopProxyWithin(t, p, 4*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(sock)); !os.IsNotExist(err) {
		t.Errorf("proxy temp dir %s still exists after Stop (err=%v)", filepath.Dir(sock), err)
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "agy-run-net-") {
			t.Errorf("leftover net proxy dir: %s", ent.Name())
		}
	}
}

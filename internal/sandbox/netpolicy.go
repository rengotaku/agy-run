package sandbox

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/rengotaku/agy-run/internal/netbridge"
)

// LocalAddresses is the current host's interface addresses and their subnets.
type LocalAddresses struct {
	IPs  []net.IP
	Nets []*net.IPNet
}

// TargetPolicy decides whether a proxy request may connect to a resolved
// address and returns the numeric address to dial (never re-resolving names).
// Lookup and LocalAddrs are injectable so tests do not touch the network or
// the real host interfaces.
type TargetPolicy struct {
	Allow      []netbridge.AllowRule
	Lookup     func(ctx context.Context, host string) ([]net.IP, error)
	LocalAddrs func() (LocalAddresses, error)
}

// DialDecision is the outcome of resolving and judging one target. DialAddrs
// lists every allowed resolved address in resolver order (DialAddr is the
// first of them), so the proxy can fall back when the first dial fails.
type DialDecision struct {
	DialAddr      string
	DialAddrs     []string
	Blocked       bool
	BlockedIP     string
	BlockedTarget string
	Reason        string
}

// NewTargetPolicy builds a policy for the given allow rules using the real
// resolver and interface list.
func NewTargetPolicy(allow []netbridge.AllowRule) *TargetPolicy {
	pol := &TargetPolicy{Allow: allow}
	pol.Lookup = defaultLookupIPs
	pol.LocalAddrs = systemLocalAddresses
	return pol
}

func defaultLookupIPs(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func systemLocalAddresses() (LocalAddresses, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return LocalAddresses{}, err
	}
	var out LocalAddresses
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return LocalAddresses{}, err
		}
		for _, a := range addrs {
			var ip net.IP
			var mask net.IPMask
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
				mask = v.Mask
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				ip = v4
				if len(mask) == net.IPv6len {
					mask = mask[12:]
				}
				if len(mask) == 0 {
					mask = net.CIDRMask(32, 32)
				}
				n := &net.IPNet{IP: ip.Mask(mask), Mask: mask}
				out.IPs = append(out.IPs, ip)
				out.Nets = append(out.Nets, n)
				continue
			}
			if len(mask) == 0 {
				mask = net.CIDRMask(128, 128)
			}
			n := &net.IPNet{IP: ip.Mask(mask), Mask: mask}
			out.IPs = append(out.IPs, ip)
			out.Nets = append(out.Nets, n)
		}
	}
	return out, nil
}

func isLocalhostName(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

// Decide resolves host once, filters blocked addresses (unless explicitly
// allowed), and returns the first allowed resolved address in ip:port form.
func (pol *TargetPolicy) Decide(ctx context.Context, host string, port int) (DialDecision, error) {
	target := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	dec := DialDecision{BlockedTarget: target}
	local, err := pol.LocalAddrs()
	if err != nil {
		dec.Blocked = true
		dec.Reason = "interface list unavailable: " + err.Error()
		return dec, nil
	}

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else if isLocalhostName(host) {
		ips = []net.IP{net.ParseIP("127.0.0.1")}
	} else {
		lookup := pol.Lookup
		if lookup == nil {
			lookup = defaultLookupIPs
		}
		ips, err = lookup(ctx, host)
		if err != nil {
			return dec, err
		}
	}
	if len(ips) == 0 {
		return dec, fmt.Errorf("no addresses for %s", host)
	}

	toDialAddrs := func(list []net.IP) []string {
		out := make([]string, 0, len(list))
		for _, ip := range list {
			out = append(out, net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port)))
		}
		return out
	}
	if allowExactHost(pol.Allow, host, port) {
		dec.DialAddrs = toDialAddrs(ips)
		dec.DialAddr = dec.DialAddrs[0]
		return dec, nil
	}

	var allowed []string
	var firstBlockedIP, firstBlockedReason string
	portAllowed := ruleAllowsPort(pol.Allow, port)
	for _, ip := range ips {
		judged, reason := judgeBlocked(ip, local)
		if (portAllowed && (isLoopbackIP(judged) || isOwnAddress(judged, local.IPs))) || reason == "" {
			allowed = append(allowed, net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port)))
			continue
		}
		if firstBlockedIP == "" {
			firstBlockedIP = judged.String()
			firstBlockedReason = reason
		}
	}
	if len(allowed) > 0 {
		dec.DialAddrs = allowed
		dec.DialAddr = allowed[0]
		return dec, nil
	}
	dec.Blocked = true
	dec.BlockedIP = firstBlockedIP
	dec.Reason = firstBlockedReason
	return dec, nil
}

func allowExactHost(rules []netbridge.AllowRule, requestedHost string, port int) bool {
	host := strings.TrimSuffix(strings.ToLower(requestedHost), ".")
	reqIP := net.ParseIP(requestedHost)
	for _, r := range rules {
		if r.Host == "" || r.Port != port {
			continue
		}
		if r.IP != nil {
			if reqIP != nil && reqIP.Equal(r.IP) {
				return true
			}
			continue
		}
		if host == strings.ToLower(r.Host) {
			return true
		}
	}
	return false
}

func ruleAllowsPort(rules []netbridge.AllowRule, port int) bool {
	for _, r := range rules {
		if r.Host == "" && r.IP == nil && r.Port == port {
			return true
		}
	}
	return false
}

func isOwnAddress(ip net.IP, locals []net.IP) bool {
	for _, l := range locals {
		if l.Equal(ip) {
			return true
		}
		if l4, ip4 := l.To4(), ip.To4(); l4 != nil && ip4 != nil && l4.Equal(ip4) {
			return true
		}
	}
	return false
}

func isLoopbackIP(ip net.IP) bool {
	return ip.IsLoopback()
}

// judgeBlocked returns the IPv4-embedded address to judge when applicable and
// a non-empty reason when the address must not be reached.
func judgeBlocked(ip net.IP, local LocalAddresses) (judged net.IP, reason string) {
	judged = normalizeEmbedded(ip)
	if r := blockedReason(judged); r != "" {
		return judged, r
	}
	if isOwnAddress(judged, local.IPs) {
		return judged, "local-interface"
	}
	for _, n := range local.Nets {
		if n.Contains(judged) {
			return judged, "local-subnet"
		}
	}
	return judged, ""
}

// normalizeEmbedded extracts the IPv4 address from ::ffff:0:0/96 and
// 64:ff9b::/96 so both are judged by their embedded IPv4.
func normalizeEmbedded(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	if len(ip) == net.IPv6len {
		isNat64 := ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b
		zeroPrefix := true
		for i := 4; i < 12; i++ {
			if ip[i] != 0 {
				zeroPrefix = false
				break
			}
		}
		if isNat64 && zeroPrefix {
			return net.IPv4(ip[12], ip[13], ip[14], ip[15]).To4()
		}
	}
	return ip
}

func blockedReason(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0:
			return "unspecified"
		case v4[0] == 10:
			return "private"
		case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
			return "private"
		case v4[0] == 192 && v4[1] == 168:
			return "private"
		case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127:
			return "cgnat"
		case v4[0] == 127:
			return "loopback"
		case v4[0] == 169 && v4[1] == 254:
			return "link-local"
		case v4[0] >= 224 && v4[0] <= 239:
			return "multicast"
		}
		return ""
	}
	if len(ip) == net.IPv6len {
		allZero := true
		for _, b := range ip {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return "unspecified"
		}
		if ip.Equal(net.IPv6loopback) {
			return "loopback"
		}
		if ip[0]&0xfe == 0xfc {
			return "private"
		}
		if ip[0] == 0xfe && ip[1]&0xc0 == 0x80 {
			return "link-local"
		}
		if ip[0] == 0xff {
			return "multicast"
		}
	}
	return ""
}

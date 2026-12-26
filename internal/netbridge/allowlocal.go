// Package netbridge implements the tiny in-sandbox TCP-to-unix bridge that
// agy-run uses to reach the host-side logging proxy after network isolation,
// plus parsing for AGY_RUN_SANDBOX_ALLOW_LOCAL.
package netbridge

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

const (
	// NetBridgePath is the fixed path where agy-run's own executable is
	// bind-mounted read-only inside the sandbox.
	NetBridgePath = "/tmp/.agy-run-net-bridge"
	// HiddenCommand is the undocumented subcommand used inside the sandbox.
	HiddenCommand = "__net-bridge"
	// BridgeEnableEnv is set by bwrap for the hidden subcommand. Direct calls
	// outside the sandbox lack it and exit 2.
	BridgeEnableEnv = "AGY_RUN_SANDBOX_BRIDGE"
	// NoProxyValue is passed as NO_PROXY/no_proxy in isolated network mode.
	NoProxyValue = "localhost,127.0.0.1,::1"
)

// AllowRule is one parsed entry from AGY_RUN_SANDBOX_ALLOW_LOCAL.
// A port-only rule has Host == "" and IP == nil.
type AllowRule struct {
	Port int
	Host string // lower-case hostname, or canonical IP string when IP != nil
	IP   net.IP
}

// InvalidAllowLocalError reports the offending AGY_RUN_SANDBOX_ALLOW_LOCAL item.
type InvalidAllowLocalError struct {
	Value string
}

func (e *InvalidAllowLocalError) Error() string {
	return fmt.Sprintf("invalid AGY_RUN_SANDBOX_ALLOW_LOCAL value: %q", e.Value)
}

// ParseAllowLocal parses comma-separated allow entries: a port (1..65535), a
// hostname:port, an IPv4:port, or [IPv6]:port. Leading/trailing whitespace and
// empty elements are ignored. Any unreadable element is an error naming the
// offending value.
func ParseAllowLocal(raw string) ([]AllowRule, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var rules []AllowRule
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		rule, err := parseAllowItem(item)
		if err != nil {
			return nil, &InvalidAllowLocalError{Value: item}
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// AllowLocalPorts returns the unique port-only ports, sorted ascending.
func AllowLocalPorts(rules []AllowRule) []int {
	seen := map[int]bool{}
	var ports []int
	for _, r := range rules {
		if r.Host == "" && r.IP == nil && !seen[r.Port] {
			seen[r.Port] = true
			ports = append(ports, r.Port)
		}
	}
	sort.Ints(ports)
	return ports
}

func parseAllowItem(item string) (AllowRule, error) {
	if strings.ContainsAny(item, "/*?@\\ \t\r\n") {
		return AllowRule{}, fmt.Errorf("invalid characters")
	}
	if !strings.Contains(item, ":") {
		port, err := parsePort(item)
		if err != nil {
			return AllowRule{}, err
		}
		return AllowRule{Port: port}, nil
	}
	if strings.HasPrefix(item, "[") {
		end := strings.IndexByte(item, ']')
		if end <= 1 || end+2 > len(item) || item[end+1] != ':' {
			return AllowRule{}, fmt.Errorf("bad bracketed address")
		}
		host := item[1:end]
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return AllowRule{}, fmt.Errorf("bad IPv6 address")
		}
		port, err := parsePort(item[end+2:])
		if err != nil {
			return AllowRule{}, err
		}
		return AllowRule{Port: port, Host: ip.String(), IP: ip}, nil
	}
	if strings.Count(item, ":") != 1 {
		return AllowRule{}, fmt.Errorf("too many colons")
	}
	host, portStr, _ := strings.Cut(item, ":")
	if host == "" || portStr == "" {
		return AllowRule{}, fmt.Errorf("empty host or port")
	}
	port, err := parsePort(portStr)
	if err != nil {
		return AllowRule{}, err
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return AllowRule{}, fmt.Errorf("unbracketed IPv6")
		}
		ip4 := ip.To4()
		return AllowRule{Port: port, Host: ip4.String(), IP: ip4}, nil
	}
	if !validHostname(host) {
		return AllowRule{}, fmt.Errorf("bad hostname")
	}
	return AllowRule{Port: port, Host: strings.ToLower(host)}, nil
}

func parsePort(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty port")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("non-digit port")
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("port out of range")
	}
	return n, nil
}

func validHostname(h string) bool {
	if h == "" || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return false
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return false
		}
	}
	return true
}

package storage

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/3"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func address(input string) netip.Addr {
	input = strings.TrimSpace(input)
	if host, _, err := net.SplitHostPort(input); err == nil {
		input = host
	}
	addr, _ := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(input, "["), "]"))
	return addr.WithZone("").Unmap()
}

func isLocal(a netip.Addr) bool {
	if !a.IsGlobalUnicast() || a.IsPrivate() || (a.Is6() && a.As16()[0]>>5 != 1) {
		return true
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func SafeAddress(raw string) string {
	a := address(raw)
	if !a.IsValid() {
		return ""
	}
	if isLocal(a) {
		return a.String()
	}
	if a.Is6() {
		// Keep all three groups, even when the third group is zero. The
		// original SQLite key is e.g. "2001:4860:0::", not "2001:4860::".
		b := a.As16()
		group := binary.BigEndian.Uint16
		return fmt.Sprintf("%x:%x:%x::", group(b[:2]), group(b[2:4]), group(b[4:6]))
	}
	return netip.PrefixFrom(a, 24).Masked().Addr().String()
}

func first(r *http.Request, header string) string {
	value, _, _ := strings.Cut(r.Header.Get(header), ",")
	return strings.TrimSpace(value)
}

// RemoteAddress reproduces listener geography attribution. Never use it for
// authentication. Web Admin must call ProxyTrust.Resolve instead.
func RemoteAddress(r *http.Request) string {
	for _, header := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
		if ip := first(r, header); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

type ProxyTrust struct{ prefixes []netip.Prefix }

func NewProxyTrust(csv string) (*ProxyTrust, error) {
	p := new(ProxyTrust)
	for _, raw := range strings.Split(csv, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		host, mask, hasMask := strings.Cut(entry, "/")
		a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy address: %s", entry)
		}
		a = a.WithZone("").Unmap()
		bits := a.BitLen()
		if hasMask {
			bits, err = strconv.Atoi(mask)
			if err != nil || bits < 1 || bits > a.BitLen() {
				return nil, fmt.Errorf("trusted proxy CIDR must use a prefix between 1 and %d: %s", a.BitLen(), entry)
			}
		}
		p.prefixes = append(p.prefixes, netip.PrefixFrom(a, bits))
	}
	return p, nil
}

type RequestContext struct {
	ClientAddress, Host, ImmediateAddress, Origin, Protocol string
	Secure, TrustedProxy                                    bool
}

func (p *ProxyTrust) Resolve(r *http.Request) RequestContext {
	ip := address(r.RemoteAddr)
	c := RequestContext{Host: r.Host, Protocol: "http"}
	if ip.IsValid() {
		c.ImmediateAddress = ip.String()
	}
	c.ClientAddress = c.ImmediateAddress
	if r.TLS != nil {
		c.Protocol = "https"
	}
	if p != nil {
		for _, prefix := range p.prefixes {
			if prefix.Contains(ip) {
				c.TrustedProxy = true
				break
			}
		}
	}
	if c.TrustedProxy {
		if forward := address(first(r, "X-Forwarded-For")); forward.IsValid() {
			c.ClientAddress = forward.String()
		}
		if proto := strings.ToLower(first(r, "X-Forwarded-Proto")); proto == "http" || proto == "https" {
			c.Protocol = proto
		}
		if host := first(r, "X-Forwarded-Host"); host != "" {
			c.Host = host
		}
	}
	c.Secure = c.Protocol == "https"
	c.Host = strings.TrimSpace(c.Host)
	if len(c.Host) > 255 || strings.ContainsAny(c.Host, `/\@`) || strings.IndexFunc(c.Host, unicode.IsSpace) >= 0 {
		c.Host = ""
	}
	if c.Host != "" {
		c.Origin = c.Protocol + "://" + c.Host
	}
	return c
}

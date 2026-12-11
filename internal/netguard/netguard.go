// Package netguard keeps outbound requests from reaching private or reserved
// destinations. Provider base URLs are operator-chosen, and a local gateway on
// loopback is a supported setup, so loopback always passes; RFC1918, unique-
// local, link-local (including cloud metadata at 169.254.169.254), multicast
// and unspecified addresses are blocked unless the operator opts in with
// GORO_ALLOW_PRIVATE_PROVIDERS.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// ErrBlocked reports a destination in a blocked range.
var ErrBlocked = errors.New("destination is a private or reserved address")

// Blocked reports whether ip is a non-public address the caller must not dial
// unless private destinations were allowed. Loopback is never blocked.
func Blocked(ip netip.Addr, allowPrivate bool) bool {
	if allowPrivate || ip.IsLoopback() {
		return false
	}
	ip = ip.Unmap()
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified()
}

// LiteralBlocked reports whether host, when it is an IP literal, is blocked.
// DNS names return false here: they are checked again at dial time, after
// resolution, so a name that rebinds to a private address is still refused.
func LiteralBlocked(host string, allowPrivate bool) bool {
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return Blocked(ip, allowPrivate)
}

// DialContext returns a dial function that resolves the address and refuses
// every blocked IP, dialing the first reachable allowed one. The returned
// connection keeps the original hostname for TLS SNI and verification: the
// transport performs TLS itself using the address it asked to dial.
func DialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 15 * time.Second}
		if ip, err := netip.ParseAddr(host); err == nil {
			if Blocked(ip, allowPrivate) {
				return nil, fmt.Errorf("%w: %s", ErrBlocked, ip)
			}
			return dialer.DialContext(ctx, network, addr)
		}
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		blocked := false
		for _, a := range addrs {
			ip, ok := netip.AddrFromSlice(a.IP)
			if !ok {
				continue
			}
			if Blocked(ip, allowPrivate) {
				blocked = true
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return nil, lastErr
		}
		if blocked {
			return nil, fmt.Errorf("%w: %s", ErrBlocked, host)
		}
		return nil, fmt.Errorf("lookup %s: no usable addresses", host)
	}
}

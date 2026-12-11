// Package netguard keeps outbound requests from reaching private or reserved
// destinations. Provider base URLs are operator-chosen, and a local gateway on
// loopback is a supported setup, so a loopback literal or the name "localhost"
// always passes; a DNS name that merely resolves to loopback does not.
// RFC1918, unique-local, link-local (including cloud metadata at
// 169.254.169.254), CGNAT, multicast, unspecified and other special-purpose
// ranges are blocked unless the operator opts in with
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

// specialRanges are non-routable or special-purpose blocks netip.IsPrivate
// does not cover: CGNAT shared space, benchmarking, documentation TEST-NETs,
// and the IPv6 documentation range.
var specialRanges = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001:db8::/32"),
	// IPv6 forms that embed an IPv4 destination: 6to4 and NAT64 can carry
	// a private IPv4 address inside an otherwise global-looking IPv6 one.
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// lookupIPAddr is net.DefaultResolver.LookupIPAddr, a var so tests can fake
// DNS answers (e.g. a name resolving to loopback).
var lookupIPAddr = net.DefaultResolver.LookupIPAddr

// Blocked reports whether ip is a non-public address the caller must not dial
// unless private destinations were allowed. Loopback is never blocked here:
// a loopback *literal* (or the name "localhost") is the supported local
// gateway setup. DialContext applies one extra rule — a DNS name that merely
// resolves to loopback is blocked unless explicitly allowed (see there).
func Blocked(ip netip.Addr, allowPrivate bool) bool {
	if allowPrivate || ip.IsLoopback() {
		return false
	}
	ip = ip.Unmap()
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range specialRanges {
		if p.Contains(ip) {
			return true
		}
	}
	return false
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
		addrs, err := lookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		// A DNS name that resolves to loopback is not a local gateway the
		// operator typed — it is a name pointing at this host's loopback
		// services, so refuse it unless private dialing was opted into.
		// The literal "localhost" spelling is the operator-named local
		// gateway and stays allowed, as do loopback literals handled above.
		allowLoopback := allowPrivate || strings.EqualFold(host, "localhost")
		// Dial the allowed addresses in parallel and take the first success
		// (the transport's usual Happy Eyeballs shape): trying them one by
		// one would stall up to the dial timeout per dead address — 30s on
		// a name whose first record is unreachable. Cancelling the context
		// on success aborts the losing dials.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			conn net.Conn
			err  error
		}
		results := make(chan result, len(addrs))
		allowed := 0
		blocked := false
		for _, a := range addrs {
			ip, ok := netip.AddrFromSlice(a.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if (ip.IsLoopback() && !allowLoopback) || Blocked(ip, allowPrivate) {
				blocked = true
				continue
			}
			allowed++
			go func(addr string) {
				conn, err := dialer.DialContext(ctx, network, addr)
				results <- result{conn, err}
			}(net.JoinHostPort(ip.String(), port))
		}
		var lastErr error
		for range allowed {
			r := <-results
			if r.err == nil {
				return r.conn, nil
			}
			lastErr = r.err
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

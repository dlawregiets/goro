package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestBlocked(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", false},
		{"::1", false},
		{"8.8.8.8", false},
		{"192.168.1.1", true},
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"fd00::1", true},
		{"0.0.0.0", true},
		{"100.64.0.1", true},
		{"198.18.0.1", true},
		{"203.0.113.1", true},
		{"240.0.0.1", true},
		{"2002:0a00:0001::1", true},
		{"64:ff9b::1", true},
	}
	for _, tc := range cases {
		if got := Blocked(netip.MustParseAddr(tc.ip), false); got != tc.blocked {
			t.Errorf("Blocked(%s) = %v, want %v", tc.ip, got, tc.blocked)
		}
		if got := Blocked(netip.MustParseAddr(tc.ip), true); got {
			t.Errorf("Blocked(%s, allowPrivate) = true, want false", tc.ip)
		}
	}
}

func TestLiteralBlocked(t *testing.T) {
	if LiteralBlocked("localhost", false) {
		t.Error("localhost blocked")
	}
	if !LiteralBlocked("192.168.1.1", false) {
		t.Error("private literal not blocked")
	}
	if LiteralBlocked("192.168.1.1", true) {
		t.Error("private literal blocked despite allowPrivate")
	}
	if LiteralBlocked("api.example.com", false) {
		t.Error("DNS name blocked at literal stage")
	}
}

func TestDialBlockedLiteral(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := DialContext(false)(ctx, "tcp", net.JoinHostPort("192.168.0.1", "443"))
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("dial private literal error = %v, want ErrBlocked", err)
	}
	_, err = DialContext(false)(ctx, "tcp", net.JoinHostPort("127.0.0.1", "1"))
	if errors.Is(err, ErrBlocked) {
		t.Fatalf("dial loopback error = %v, must not be ErrBlocked", err)
	}
}

// TestDialDNSNameResolvingToLoopbackIsBlocked pins the dial-time rule: a DNS
// name (not a loopback literal, not "localhost") that resolves to loopback
// is refused, while the explicit localhost spelling still dials.
func TestDialDNSNameResolvingToLoopbackIsBlocked(t *testing.T) {
	orig := lookupIPAddr
	lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	t.Cleanup(func() { lookupIPAddr = orig })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := DialContext(false)(ctx, "tcp", net.JoinHostPort("evil.example", "443"))
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("dial name resolving to loopback: err = %v, want ErrBlocked", err)
	}
	// "localhost" is the operator-named local gateway: it must get past the
	// guard (and then fail to connect to port 1, not with ErrBlocked).
	_, err = DialContext(false)(ctx, "tcp", net.JoinHostPort("localhost", "1"))
	if errors.Is(err, ErrBlocked) {
		t.Fatalf("dial localhost: err = %v, must not be ErrBlocked", err)
	}
}

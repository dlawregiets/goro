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

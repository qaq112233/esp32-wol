package main

import (
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestLoginLimitsIndependentAndReset(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ip1 := netip.MustParseAddr("192.0.2.1")
	ip2 := netip.MustParseAddr("192.0.2.2")
	t.Run("IP only", func(t *testing.T) {
		a := newAuth(2, 0)
		if a.loginRetryAfter(ip1, now) != 0 || a.loginRetryAfter(ip1, now) != 0 {
			t.Fatal("first two attempts should pass")
		}
		if got := a.loginRetryAfter(ip1, now.Add(time.Minute)); got != 4*time.Minute {
			t.Fatalf("retry after = %v", got)
		}
		if a.loginRetryAfter(ip2, now.Add(time.Minute)) != 0 {
			t.Fatal("different IP should not be blocked")
		}
		if a.loginRetryAfter(ip1, now.Add(loginWindow)) != 0 || a.total != 0 {
			t.Fatal("IP window should reset; disabled global limit must not count")
		}
	})
	t.Run("global only", func(t *testing.T) {
		a := newAuth(0, 2)
		if a.loginRetryAfter(ip1, now) != 0 || a.loginRetryAfter(ip2, now) != 0 {
			t.Fatal("first two attempts should pass")
		}
		if got := a.loginRetryAfter(ip1, now.Add(10*time.Second)); got != 50*time.Second {
			t.Fatalf("retry after = %v", got)
		}
		if a.loginRetryAfter(ip1, now.Add(time.Minute)) != 0 || len(a.attempts) != 0 {
			t.Fatal("global window should reset; disabled IP limit must not track IPs")
		}
	})
	t.Run("both enabled", func(t *testing.T) {
		a := newAuth(1, 2)
		if a.loginRetryAfter(ip1, now) != 0 || a.loginRetryAfter(ip1, now) != loginWindow ||
			a.loginRetryAfter(ip2, now) != 0 || a.loginRetryAfter(ip2, now) != time.Minute {
			t.Fatal("independent limits not enforced")
		}
	})
	t.Run("both disabled", func(t *testing.T) {
		a := newAuth(0, 0)
		for i := 0; i < 1000; i++ {
			if a.loginRetryAfter(ip1, now) != 0 {
				t.Fatal("disabled limits must never reject")
			}
		}
		if len(a.attempts) != 0 || a.total != 0 {
			t.Fatal("disabled limits must not track attempts")
		}
	})
}

func TestLoginIPTableBounded(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := newAuth(1, 0)
	for i := 0; i < maxLoginIPs; i++ {
		ip := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(i >> 8), byte(i)})
		if a.loginRetryAfter(ip, now) != 0 {
			t.Fatal("new IP should pass")
		}
	}
	newIP := netip.MustParseAddr("192.0.2.1")
	if a.loginRetryAfter(newIP, now) != 0 || len(a.attempts) != maxLoginIPs {
		t.Fatal("a full table must not deny new IPs or grow")
	}
	if a.loginRetryAfter(netip.MustParseAddr("2001:db8::"), now) != loginWindow {
		t.Fatal("existing IP must remain limited")
	}
	if a.loginRetryAfter(newIP, now.Add(loginWindow)) != 0 || len(a.attempts) != 1 {
		t.Fatal("expired IP entries must be swept")
	}
}

func TestLoginClientIPTrust(t *testing.T) {
	r := httptest.NewRequest("POST", "https://wol.example.test/api/login", nil)
	r.RemoteAddr = "192.0.2.1:12345"
	r.Header.Set("X-Real-IP", "203.0.113.1")
	s := &server{}
	if got := s.clientIP(r); got != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("untrusted header accepted: %v", got)
	}
	s.config.trustedProxy = netip.MustParseAddr("192.0.2.1")
	if got := s.clientIP(r); got != netip.MustParseAddr("203.0.113.1") {
		t.Fatalf("trusted header ignored: %v", got)
	}
	r.Header.Set("X-Real-IP", "invalid")
	if got := s.clientIP(r); got != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("invalid header did not fall back to peer: %v", got)
	}
}

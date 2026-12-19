package ipfilter

import (
	"net/netip"
	"testing"
)

func TestBlockedAddrCoversReservedAndProbes(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.0.0.1",
		"10.0.0.1",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.168.0.1",
		"198.18.0.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:0:127.0.0.1",
		"64:ff9b::10.0.0.1",
		"64:ff9b:1::1",
		"2001::1",
		"2001:db8::1",
		"2002:7f00:1::1",
		"fc00::1",
		"fd00:ec2::254",
		"fe80::1",
		"fec0::1",
		"fec0::1%eth0",
		"ff02::1",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		reason, ok := BlockedAddr(addr)
		if !ok || reason == "" {
			t.Errorf("BlockedAddr(%s) = (%q, %v), want blocked with non-empty reason", raw, reason, ok)
		}
		if !IsBlocked(addr) {
			t.Errorf("IsBlocked(%s) = false, want true", raw)
		}
	}

	if reason, ok := BlockedAddr(netip.Addr{}); !ok || reason == "" {
		t.Errorf("BlockedAddr(invalid) = (%q, %v), want blocked", reason, ok)
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if reason, ok := BlockedAddr(addr); ok {
			t.Errorf("BlockedAddr(%s) = (%q, true), want allowed", raw, reason)
		}
		if IsBlocked(addr) {
			t.Errorf("IsBlocked(%s) = true, want false", raw)
		}
	}
}

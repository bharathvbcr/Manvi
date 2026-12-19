// Package ipfilter provides the shared IP address blocklist enforced by both
// manvi/fetch and manvi/sandbox to prevent SSRF and egress containment bypasses
// against loopback, private, link-local, metadata, translation, tunnel, and
// other reserved IPv4/IPv6 ranges.
package ipfilter

import (
	"net/netip"
	"slices"
)

// PrefixRule pairs a reserved or special-purpose IP prefix with a human-readable
// refusal reason.
type PrefixRule struct {
	Prefix netip.Prefix
	Reason string
}

// reservedPrefixes are the ranges net/netip has no dedicated predicate for.
var reservedPrefixes = []PrefixRule{
	{netip.MustParsePrefix("0.0.0.0/8"), `"this network" — 0.x.y.z reaches the local host on common stacks`},
	{netip.MustParsePrefix("100.64.0.0/10"), "carrier-grade NAT"},
	{netip.MustParsePrefix("192.0.0.0/24"), "IETF protocol assignments"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation range"},
	{netip.MustParsePrefix("192.88.99.0/24"), "deprecated 6to4 relay anycast"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking range"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation range"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation range"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"},
	// Everything below embeds, or can be made to embed, an IPv4 address. Each is
	// refused whole rather than decoded: the embedded address is chosen by
	// whoever controls the DNS answer, none of these carries public traffic,
	// and a decoder is one more parser to get wrong.
	{netip.MustParsePrefix("::/96"), "IPv4-compatible or unspecified — a deprecated embedding of the v4 space"},
	{netip.MustParsePrefix("::ffff:0:0:0/96"), "SIIT IPv4-translated — a translation of the v4 space"},
	{netip.MustParsePrefix("64:ff9b::/96"), "NAT64 — a translation of the v4 space"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "local-use NAT64 — a translation of the v4 space"},
	{netip.MustParsePrefix("2002::/16"), "6to4 — a tunnel to an embedded v4 address"},
	{netip.MustParsePrefix("2001::/23"), "IETF protocol assignments, including Teredo and ORCHID"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation range"},
	{netip.MustParsePrefix("3fff::/20"), "documentation range"},
	{netip.MustParsePrefix("100::/64"), "discard-only"},
	{netip.MustParsePrefix("5f00::/16"), "segment-routing SIDs"},
	{netip.MustParsePrefix("fec0::/10"), "deprecated site-local"},
}

// BlockedAddr reports whether addr falls in a blocked/reserved IPv4 or IPv6
// range, and returns a human-readable reason when blocked.
func BlockedAddr(addr netip.Addr) (string, bool) {
	// The zone is not part of the address being judged, and Prefix.Contains is
	// false for any zoned address, so leaving it on would walk a literal such
	// as 2002:7f00:1::1%eth0 past every entry below.
	addr = addr.Unmap().WithZone("")
	switch {
	case !addr.IsValid():
		return "not a valid address", true
	case addr.IsUnspecified():
		return "the unspecified address", true
	case addr.IsLoopback():
		return "loopback", true
	case addr.IsPrivate():
		// Covers RFC1918 for v4 and unique-local (fc00::/7) for v6.
		return "a private network", true
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast():
		// 169.254.0.0/16 is where cloud instance metadata lives, and it is the
		// single most valuable target a server-side request forgery has.
		return "link-local — this range holds cloud instance metadata", true
	case addr.IsInterfaceLocalMulticast(), addr.IsMulticast():
		return "multicast", true
	}
	// Ranges the standard library has no predicate for, checked explicitly
	// rather than assumed public. Each is routable-looking and reaches
	// somewhere this has no business being.
	for _, blocked := range reservedPrefixes {
		if blocked.Prefix.Contains(addr) {
			return blocked.Reason, true
		}
	}
	return "", false
}

// IsBlocked reports whether addr falls in any blocked/reserved range.
func IsBlocked(addr netip.Addr) bool {
	_, blocked := BlockedAddr(addr)
	return blocked
}

// ReservedPrefixes returns a copy of the reserved prefix rules enforced in
// addition to net/netip's built-in predicates.
func ReservedPrefixes() []PrefixRule {
	return slices.Clone(reservedPrefixes)
}

// Package clientip identifies clients for per-client limits at two levels:
//
//   - Key: the individual address (IPv4 address, or full IPv6 /128).
//   - Group: the network an attacker can mint addresses in. For IPv6 that is
//     the /64 (any host can create unlimited addresses inside its /64,
//     including link-local fe80::/64). For IPv4 it equals Key.
//
// Limits are applied per Key, with a larger aggregate limit per Group, so one
// device cannot exhaust the limits of every other device sharing its /64
// (on a typical LAN with SLAAC, every IPv6 device shares one /64).
package clientip

import (
	"net"
	"net/netip"
)

// Client is a remote peer's limit keys.
type Client struct {
	Key   string
	Group string
}

// Parse returns the limit keys for addr, which may be "host:port" or a bare host.
func Parse(addr string) Client {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return Client{Key: host, Group: host}
	}
	ip = ip.WithZone("").Unmap()
	key := ip.String()
	if ip.Is4() {
		return Client{Key: key, Group: key}
	}
	p, err := ip.Prefix(64)
	if err != nil {
		return Client{Key: key, Group: key}
	}
	return Client{Key: key, Group: p.String()}
}

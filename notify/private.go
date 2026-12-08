package notify

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// A webhook that points at this network can reach things the sender must not:
// the Bridge's own API, a router, a printer. A channel made now may only target
// the public internet unless its owner says the address is on their network
// (AllowPrivate). Channels saved before that field existed are not touched.

// ErrPrivateTarget is the answer for an address on this network.
var ErrPrivateTarget = errors.New("That address is on your own network. If you meant that, tick \"This address is on my network\"")

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// privateIP is true for loopback, private, link-local, shared (CGNAT),
// unspecified and multicast addresses.
func privateIP(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsUnspecified() || a.IsMulticast() || cgnat.Contains(a)
}

// lookupAddrs resolves a host name. A test swaps it.
var lookupAddrs = func(ctx context.Context, host string) ([]netip.Addr, error) {
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	return ips, err
}

// CheckPublicURL refuses a URL whose host is, or resolves to, an address on
// this network. A name that does not resolve passes: it cannot reach anything
// now, and the dial check at send time covers a name that resolves later.
func CheckPublicURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return nil // Validate reports a bad address
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return ErrPrivateTarget
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if privateIP(a) {
			return ErrPrivateTarget
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	addrs, err := lookupAddrs(ctx, host)
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if privateIP(a) {
			return ErrPrivateTarget
		}
	}
	return nil
}

// publicClient dials only public addresses, checked on the address actually
// connected to, so a name that resolves to a public address when the channel is
// saved and a private one later (DNS rebinding) is still refused. It uses no
// proxy: a proxy's own address would be the one dialled.
var publicClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: sameRequestOnly,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return ErrPrivateTarget
				}
				if a, err := netip.ParseAddr(host); err != nil || privateIP(a) {
					return ErrPrivateTarget
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
	},
}

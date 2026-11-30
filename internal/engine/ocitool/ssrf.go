package ocitool

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// ErrPrivateNetworkBlocked is returned when an outbound registry or token
// exchange request resolves to a loopback, private, CGNAT, link-local, or
// otherwise non-public IP address.
var ErrPrivateNetworkBlocked = errors.New("ocitool: connection to private or non-public network address blocked")

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this network"
	netip.MustParsePrefix("10.0.0.0/8"),     // RFC 1918 private
	netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 CGNAT
	netip.MustParsePrefix("127.0.0.0/8"),    // RFC 1122 loopback
	netip.MustParsePrefix("169.254.0.0/16"), // RFC 3927 link-local / cloud metadata
	netip.MustParsePrefix("172.16.0.0/12"),  // RFC 1918 private
	netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("192.168.0.0/16"), // RFC 1918 private
	netip.MustParsePrefix("198.18.0.0/15"),  // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved / broadcast
	netip.MustParsePrefix("::1/128"),        // IPv6 loopback
	netip.MustParsePrefix("100::/64"),       // RFC 6666 discard
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 NAT64 local-use
	netip.MustParsePrefix("fc00::/7"),       // RFC 4193 IPv6 ULA
	netip.MustParsePrefix("fe80::/10"),      // RFC 4291 IPv6 link-local
}

// isBlockedIP returns true if addr falls into any loopback, private, CGNAT,
// link-local, ULA, multicast, unspecified, or reserved non-public IP range.
// IPv4-mapped IPv6 addresses (for example ::ffff:127.0.0.1) are unmapped before
// checking so they cannot bypass IPv4 rules.
func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	for _, pfx := range blockedIPPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func newGuardedHTTPClient(
	timeout time.Duration,
	allowPrivate bool,
	allowPlainHTTP bool,
	tlsCfg *tls.Config,
) *http.Client {
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}

	var clonedTLS *tls.Config
	if tlsCfg != nil {
		clonedTLS = tlsCfg.Clone()
	} else {
		clonedTLS = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never allow ambient HTTP_PROXY to bypass SSRF dial checks.
		DialContext:           guardedDialContext(dialer, allowPrivate),
		TLSClientConfig:       clonedTLS,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("ocitool: stopped after 5 redirects")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "https" && (!allowPlainHTTP || scheme != "http") {
				return fmt.Errorf("ocitool: redirect to disallowed scheme %q", req.URL.Scheme)
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func guardedDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("ocitool: invalid dial address %q: %w", address, err)
		}

		// Strip IPv6 zone identifier if any.
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if !allowPrivate && isBlockedIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrPrivateNetworkBlocked, ip.Unmap().String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("ocitool: resolve host %q: %w", host, lookupErr)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("ocitool: host %q resolved to no IP addresses", host)
		}

		if !allowPrivate {
			for _, ip := range ips {
				if isBlockedIP(ip) {
					return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrPrivateNetworkBlocked, host, ip.Unmap().String())
				}
			}
		}

		// Dial the already-validated IP literals directly to defeat DNS rebinding.
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

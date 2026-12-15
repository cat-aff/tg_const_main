// Package providerhttp connects to Telegram and ApproverBot through the
// system resolver, falling back to public DNS on container DNS failures.
package providerhttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

func providerDial(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 6 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, network, address)
	var dns *net.DNSError
	if !errors.As(err, &dns) || (!dns.IsNotFound && !dns.IsTemporary) {
		return conn, err
	}
	host, port, splitErr := net.SplitHostPort(address)
	if splitErr != nil {
		return nil, err
	}
	// Use the original TLS hostname even when the container resolver fails.
	for _, server := range []string{"1.1.1.1:53", "8.8.8.8:53"} {
		resolver := net.Resolver{PreferGo: true, Dial: func(c context.Context, n, _ string) (net.Conn, error) { return dialer.DialContext(c, n, server) }}
		lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
		ips, lookupErr := resolver.LookupIP(lookup, "ip4", host)
		cancel()
		if lookupErr == nil && len(ips) > 0 {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		}
	}
	return nil, err
}

func New(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConnsPerHost = 32
	transport.DialContext = providerDial
	return &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

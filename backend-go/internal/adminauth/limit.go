package adminauth

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const loginLimit = 15
const window = 15 * time.Minute

type attempts struct {
	count   int
	expires time.Time
}
type limiter struct {
	mu       sync.Mutex
	byClient map[string]attempts
	cleanup  time.Time
	trusted  []netip.Prefix
}

func newLimiter(proxy string) *limiter {
	l := &limiter{byClient: make(map[string]attempts)}
	aliases := map[string]string{
		"loopback":    "127.0.0.0/8,::1/128",
		"linklocal":   "169.254.0.0/16,fe80::/10",
		"uniquelocal": "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7",
	}
	for _, raw := range strings.Split(proxy, ",") {
		value := strings.TrimSpace(raw)
		if alias, ok := aliases[value]; ok {
			value = alias
		}
		for _, cidr := range strings.Split(value, ",") {
			if prefix, err := netip.ParsePrefix(cidr); err == nil {
				l.trusted = append(l.trusted, prefix)
			} else if addr, err := netip.ParseAddr(cidr); err == nil {
				l.trusted = append(l.trusted, netip.PrefixFrom(addr, addr.BitLen()))
			}
		}
	}
	return l
}

func (l *limiter) trustedIP(addr netip.Addr) bool {
	for _, prefix := range l.trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (l *limiter) client(r *http.Request) string {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	addr, _ := netip.ParseAddr(ip)
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(chain) - 1; i >= 0 && l.trustedIP(addr.Unmap()); i-- {
		forwarded, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			break
		}
		addr = forwarded
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 56).Masked().String()
	}
	return addr.String()
}

func (l *limiter) allow(w http.ResponseWriter, r *http.Request) bool {
	key := l.client(r)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !now.Before(l.cleanup) {
		for id, a := range l.byClient {
			if !now.Before(a.expires) {
				delete(l.byClient, id)
			}
		}
		l.cleanup = now.Add(window)
	}
	a := l.byClient[key]
	if !now.Before(a.expires) {
		a = attempts{expires: now.Add(window)}
	}
	a.count++
	l.byClient[key] = a
	reset := int(a.expires.Sub(now).Seconds() + 0.999)
	w.Header().Set("RateLimit-Policy", "15;w=900")
	w.Header().Set("RateLimit", fmt.Sprintf("limit=%d, remaining=%d, reset=%d", loginLimit, max(0, loginLimit-a.count), reset))
	if a.count > loginLimit {
		w.Header().Set("Retry-After", strconv.Itoa(reset))
		return false
	}
	return true
}

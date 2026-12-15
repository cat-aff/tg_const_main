// Package approver resolves campaign links through the ApproverBot MCP endpoint.
package approver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"brandbot/internal/studio"
	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/sync/singleflight"
)

type doc = bson.M

func failure(status int, message string) *studio.Error {
	return &studio.Error{Status: status, Message: message}
}

var (
	channelPattern = regexp.MustCompile(`^-?[1-9][0-9]{0,18}$`)
	linkPattern    = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	unavailable    = failure(503, "ApproverBot тимчасово недоступний. Спробуйте ще раз.")
	unconfigured   = failure(409, "Підключення до ApproverBot ще не налаштовано.")
	malformed      = failure(503, "ApproverBot повернув некоректні дані посилання.")
	notAllowed     = failure(403, "Цей канал ApproverBot недоступний.")
)

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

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

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = providerDial
	return &http.Client{Timeout: 8 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type client struct {
	http              *http.Client
	endpoint, key     string
	channels          map[string]string
	life              context.Context
	close             context.CancelFunc
	next              atomic.Int64
	initMu            sync.Mutex
	protocol, session string
	ready             bool
	discoveryMu       sync.Mutex
	tools             map[string]bool
	searchQuery       bool
	catalogMu         sync.Mutex
	nextCatalog       time.Time
	titles            map[string]string
	references        singleflight.Group
}

func newClient(h *http.Client, endpoint, key string, channels map[string]string) *client {
	life, cancel := context.WithCancel(context.Background())
	return &client{http: h, endpoint: endpoint, key: key, channels: channels, life: life, close: cancel, protocol: "2025-03-26"}
}

func (c *client) rpc(ctx context.Context, method string, params doc) (doc, error) {
	if c.key == "" {
		return nil, unconfigured
	}
	if !validEndpoint(c.endpoint) || c.life.Err() != nil {
		return nil, unavailable
	}
	reqBody := doc{"jsonrpc": "2.0", "method": method, "params": params}
	var id int64
	if method != "notifications/initialized" {
		id = c.next.Add(1)
		reqBody["id"] = id
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, unavailable
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.life, cancel)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, unavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("MCP-Protocol-Version", c.protocol)
	if c.session != "" {
		req.Header.Set("MCP-Session-Id", c.session)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 401, 403:
		return nil, failure(422, "ApproverBot відхилив Bearer-ключ.")
	case 429:
		return nil, failure(429, unavailable.Message)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, unavailable
	}
	const maxBody = 2 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, unavailable
	}
	if method == "initialize" {
		c.session = res.Header.Get("MCP-Session-Id")
	}
	if id == 0 {
		return nil, nil
	}
	var reply struct {
		ID     int64 `json:"id"`
		Result doc   `json:"result"`
		Error  any   `json:"error"`
	}
	if json.Unmarshal(body, &reply) != nil || reply.ID != id || reply.Result == nil || reply.Error != nil {
		return nil, failure(503, "ApproverBot не повернув результат запиту.")
	}
	return reply.Result, nil
}

func (c *client) initialize(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.ready {
		return nil
	}
	c.session = ""
	result, err := c.rpc(ctx, "initialize", doc{"protocolVersion": c.protocol, "capabilities": doc{}, "clientInfo": doc{"name": "Brandbot", "version": "1.0.0"}})
	if err != nil {
		return err
	}
	proto, ok := result["protocolVersion"].(string)
	if !ok || proto == "" {
		return failure(503, "ApproverBot не підтвердив протокол MCP.")
	}
	c.protocol = proto
	if _, err = c.rpc(ctx, "notifications/initialized", doc{}); err != nil {
		return err
	}
	c.ready = true
	return nil
}

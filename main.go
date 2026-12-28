package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const model = "glimmer"

var tail = netip.MustParsePrefix("100.64.0.0/10")
var routes = map[string]bool{
	"/v1/chat/completions": true, "/v1/completions": true, "/v1/messages": true,
	"/v1/messages/count_tokens": true, "/v1/responses": true,
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func duration(k, d string) time.Duration {
	v, e := time.ParseDuration(env(k, d))
	if e != nil || v <= 0 {
		log.Fatal("invalid ", k)
	}
	return v
}
func key(k, d string) string {
	b, e := os.ReadFile(env(k, d))
	s := strings.TrimSpace(string(b))
	if e != nil || len(s) < 32 || strings.ContainsAny(s, " \r\n\t") {
		log.Fatal("missing or invalid key file: ", k)
	}
	return s
}
func endpoint(s string) (netip.AddrPort, error) {
	a, e := netip.ParseAddrPort(s)
	if e != nil || !a.Addr().Is4() || a.Port() == 0 || !(a.Addr().IsLoopback() || tail.Contains(a.Addr())) {
		return a, errors.New("use a loopback or Tailscale IPv4:port")
	}
	return a, nil
}

// An isolated Docker bridge on the gateway host can be used by a sibling
// container with a stable IP. Never accept a wildcard or a whole client subnet.
func listener(s, peer string) (netip.AddrPort, netip.Addr, error) {
	addr, err := netip.ParseAddrPort(s)
	if err != nil || !addr.Addr().Is4() || addr.Port() == 0 {
		return addr, netip.Addr{}, errors.New("invalid listener")
	}
	if addr.Addr().IsLoopback() {
		return addr, netip.Addr{}, nil
	}
	p, err := netip.ParseAddr(peer)
	if err == nil && p.Is4() && p != addr.Addr() &&
		((tail.Contains(addr.Addr()) && tail.Contains(p)) ||
			(addr.Addr().IsPrivate() && p.IsPrivate() && netip.PrefixFrom(addr.Addr(), 24).Contains(p))) {
		return addr, p, nil
	}
	return addr, netip.Addr{}, errors.New("use loopback, Tailscale, or an isolated private bridge with one CLIENT_IP")
}

type gateway struct {
	bridge                                                      bool
	observed                                                    atomic.Pointer[observation]
	clientKey, helperKey                                        string
	target                                                      *url.URL
	peer                                                        netip.Addr
	client                                                      *http.Client
	proxy                                                       *httputil.ReverseProxy
	startLimit, requestLimit, poll                              time.Duration
	wake                                                        func() error
	mu                                                          sync.Mutex
	flight                                                      *flight
	budget                                                      chan struct{}
	active, requests, failures, wakes, conflicts, last, readyMS atomic.Int64
}
type flight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  string
}

func newGateway(target, key, internal string) *gateway {
	u, e := url.Parse("http://" + target)
	if e != nil {
		panic(e)
	}
	// Always dial the peer for the wake probe. A reused TCP socket from before
	// sleep can hang on a read, which is not evidence that the peer is offline.
	tr := &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 20 * time.Second}).DialContext,
		DisableKeepAlives: true, DisableCompression: true}
	g := &gateway{target: u, clientKey: key, helperKey: internal, startLimit: 3 * time.Minute, requestLimit: 20 * time.Minute,
		poll: time.Second, budget: make(chan struct{}, 12), client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	g.proxy = &httputil.ReverseProxy{Transport: tr, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(u)
			p.Out.Host = u.Host
			p.Out.URL.RawQuery = ""
			p.Out.Header = make(http.Header)
			for _, k := range []string{"Accept", "Anthropic-Version", "Anthropic-Beta", "OpenAI-Beta", "X-Session-Conversations", "X-Opencode-Session-Id", "X-Session-Id"} {
				for _, v := range p.In.Header.Values(k) {
					p.Out.Header.Add(k, v)
				}
			}
			p.Out.Header.Set("Content-Type", "application/json")
			p.Out.Header.Set("Authorization", "Bearer "+internal)
		}, ErrorLog: log.New(io.Discard, "", 0),
		ModifyResponse: func(r *http.Response) error {
			if r.StatusCode >= 300 && r.StatusCode < 400 {
				return errors.New("redirect refused")
			}
			if r.StatusCode >= 400 {
				g.failures.Add(1)
			}
			if r.Header.Get("X-Glimmer-State") == "gaming" {
				g.conflicts.Add(1)
			}
			r.Header.Del("X-Glimmer-State")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			g.failures.Add(1)
			if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
				fail(w, r, 504, "Inference deadline exceeded")
			} else {
				fail(w, r, 503, "Local inference interrupted")
			}
		}}
	return g
}
func sendMagic(mac net.HardwareAddr, dst *net.UDPAddr) error {
	data := bytes.Repeat([]byte{255}, 6)
	data = append(data, bytes.Repeat(mac, 16)...)
	c, e := net.DialUDP("udp4", nil, dst)
	if e != nil {
		return e
	}
	defer c.Close()
	_, e = c.Write(data)
	return e
}
func (g *gateway) control(ctx context.Context, method, path string) (int, string, error) {
	req, _ := http.NewRequestWithContext(ctx, method, g.target.String()+path, nil)
	req.Header.Set("Authorization", "Bearer "+g.helperKey)
	res, e := g.client.Do(req)
	if e != nil {
		g.observe("unreachable")
		return 0, "", e
	}
	defer res.Body.Close()
	if res.StatusCode == 200 || res.Header.Get("X-Glimmer-State") == "gaming" {
		g.observe(res.Header.Get("X-Glimmer-State"))
	} else {
		g.observe("unavailable")
	}
	return res.StatusCode, res.Header.Get("X-Glimmer-State"), nil
}

// Only transport failure before contact may trigger a magic packet. Never retry inference.
func (g *gateway) start(ctx context.Context) string {
	began := time.Now()
	defer func() { g.readyMS.Store(time.Since(began).Milliseconds()) }()
	sent := false
	for {
		probe, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		status, state, e := g.control(probe, "GET", "/control/status")
		cancel()
		if ctx.Err() != nil {
			return "timeout"
		}
		if e == nil {
			if state == "gaming" {
				return "gaming"
			}
			if status != 200 {
				return "helper"
			}
			if state == "ready" {
				return ""
			}
			status, state, e = g.control(ctx, "POST", "/control/ready")
			if state == "gaming" {
				return "gaming"
			}
			if ctx.Err() != nil {
				return "timeout"
			}
			if e != nil || status != 200 || state != "ready" {
				return "unavailable"
			}
			return ""
		}
		if g.wake == nil {
			return "offline"
		}
		if !sent {
			var dial *net.OpError
			if !errors.As(e, &dial) || dial.Op != "dial" {
				return "unavailable"
			}
			if g.wake() != nil {
				return "wake failed"
			}
			g.wakes.Add(1)
			sent = true
		}
		select {
		case <-ctx.Done():
			return "timeout"
		case <-time.After(g.poll):
		}
	}
}
func (g *gateway) ensure(ctx context.Context) string {
	g.mu.Lock()
	f := g.flight
	if f == nil {
		startup, cancel := context.WithTimeout(context.Background(), g.startLimit)
		f = &flight{done: make(chan struct{}), cancel: cancel}
		g.flight = f
		go func() {
			defer cancel()
			result := g.start(startup)
			g.mu.Lock()
			f.result = result
			if g.flight == f {
				g.flight = nil
			}
			close(f.done)
			g.mu.Unlock()
		}()
	}
	f.waiters++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		f.waiters--
		if f.waiters == 0 && g.flight == f {
			g.flight = nil
			f.cancel()
		}
	}()
	select {
	case <-f.done:
		return f.result
	case <-ctx.Done():
		return "cancelled"
	}
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if status == 503 || status == 429 {
		w.Header().Set("Retry-After", "5")
	}
	kind := map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 503: "overloaded_error", 504: "timeout_error"}[status]
	body := map[string]any{"error": map[string]string{"message": msg, "type": kind}}
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		body["type"] = "error"
	}
	reply(w, status, body)
}
func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	addr, e := netip.ParseAddrPort(r.RemoteAddr)
	if e != nil || (!addr.Addr().IsLoopback() && addr.Addr() != g.peer && !(g.bridge && addr.Addr().IsPrivate())) || r.Header.Get("Origin") != "" {
		fail(w, r, 403, "Private clients only")
		return
	}
	if r.Method == "GET" && r.URL.Path == "/health" {
		reply(w, 200, map[string]string{"gateway": "ok"})
		return
	}
	secret := r.Header.Get("X-Api-Key")
	if a := r.Header.Get("Authorization"); a != "" {
		if !strings.HasPrefix(a, "Bearer ") || secret != "" {
			fail(w, r, 401, "Invalid API key")
			return
		}
		secret = a[7:]
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(g.clientKey)) != 1 {
		fail(w, r, 401, "Invalid API key")
		return
	}
	if r.Method == "GET" {
		m := map[string]any{"id": model, "object": "model", "owned_by": "local", "created": 0, "context_length": 524288, "type": "model", "display_name": "Glimmer 1.5 30B", "created_at": "2026-12-28T00:00:00Z"}
		switch r.URL.Path {
		case "/v1/models":
			reply(w, 200, map[string]any{"object": "list", "data": []any{m}, "has_more": false, "first_id": model, "last_id": model})
			return
		case "/v1/models/glimmer":
			reply(w, 200, m)
			return
		case "/status":
			reply(w, 200, map[string]any{"active": g.active.Load(), "requests": g.requests.Load(), "failures": g.failures.Load(), "wake_packets": g.wakes.Load(), "gaming_conflicts": g.conflicts.Load(), "last_activity_unix": g.last.Load(), "last_readiness_ms": g.readyMS.Load()})
			return
		}
	}
	if r.Method != "POST" || !routes[r.URL.Path] || r.URL.RawPath != "" {
		fail(w, r, 404, "Unknown route")
		return
	}
	select {
	case g.budget <- struct{}{}:
		defer func() { <-g.budget }()
	default:
		fail(w, r, 429, "Local queue full")
		return
	}
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if e != nil {
		fail(w, r, 413, "Unreadable request or body over 32 MiB")
		return
	}
	var input struct{ Model string }
	if json.Unmarshal(raw, &input) != nil || input.Model != model {
		fail(w, r, 400, "Send JSON with model glimmer")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	r.TransferEncoding = nil
	g.active.Add(1)
	g.requests.Add(1)
	g.last.Store(time.Now().Unix())
	defer func() { g.active.Add(-1); g.last.Store(time.Now().Unix()) }()
	if reason := g.ensure(r.Context()); reason != "" {
		g.failures.Add(1)
		if reason == "gaming" {
			g.conflicts.Add(1)
		}
		if reason == "timeout" {
			fail(w, r, 504, "Startup deadline exceeded")
			return
		}
		fail(w, r, 503, "Glimmer unavailable: "+reason)
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), g.requestLimit)
	defer stop()
	g.proxy.ServeHTTP(w, r.WithContext(ctx))
}
func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "app":
			runApp()
		case "wake":
			runWake()
		default:
			log.Fatal("unknown mode")
		}
		return
	}
	listen, peer, e := listener(env("LISTEN", "127.0.0.1:18081"), os.Getenv("CLIENT_IP"))
	if e != nil {
		log.Fatal(e)
	}
	target, e := endpoint(env("HELPER", "127.0.0.1:18082"))
	if e != nil {
		log.Fatal(e)
	}
	a, b := key("CLIENT_KEY_FILE", "client.key"), key("HELPER_KEY_FILE", "helper.key")
	if a == b {
		log.Fatal("use independent keys")
	}
	g := newGateway(target.String(), a, b)
	g.peer = peer
	g.startLimit = duration("START_TIMEOUT", "3m")
	g.requestLimit = duration("REQUEST_TIMEOUT", "20m")
	if os.Getenv("WOL_MAC") != "" || os.Getenv("WOL_BROADCAST") != "" {
		mac, e := net.ParseMAC(os.Getenv("WOL_MAC"))
		if e != nil || len(mac) != 6 || mac[0]&1 != 0 {
			log.Fatal("invalid WOL_MAC")
		}
		ip := netip.MustParseAddr(os.Getenv("WOL_BROADCAST"))
		if !ip.Is4() || !ip.IsPrivate() || target.Addr().IsLoopback() {
			log.Fatal("WoL needs a private subnet broadcast and a remote helper")
		}
		g.wake = func() error { return sendMagic(mac, &net.UDPAddr{IP: ip.AsSlice(), Port: 9}) }
	}
	server := &http.Server{Addr: listen.String(), Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); server.Close() }()
	log.Print("Glimmer gateway on ", server.Addr)
	if e := server.ListenAndServe(); e != nil && !errors.Is(e, http.ErrServerClosed) {
		log.Fatal(e)
	}
}

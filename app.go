package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed dashboard.html
var page []byte

type observation struct {
	State string
	At    int64
}

func (g *gateway) observe(s string) {
	switch s {
	case "gaming", "stopped", "ready", "checking", "backoff", "unreachable", "unavailable":
	default:
		s = "unknown"
	}
	g.observed.Store(&observation{s, time.Now().Unix()})
}

type settings struct {
	Helper      string
	Certificate string
	MAC         string
	Broadcast   string
	Startup     int
	Timeout     int
	ClientKey   string `json:",omitempty"`
	HelperKey   string `json:",omitempty"`
}
type application struct {
	dir, password, socket string
	mu                    sync.Mutex
	config                settings
	current               atomic.Pointer[gateway]
}

func (a *application) prepare(c settings) (*gateway, error) {
	bad := errors.New("Use two distinct keys of at least 32 characters")
	for _, s := range []string{c.ClientKey, c.HelperKey} {
		if len(s) < 32 || len(s) > 256 || s == a.password {
			return nil, bad
		}
		for _, v := range s {
			if v < 33 || v > 126 {
				return nil, bad
			}
		}
	}
	if c.ClientKey == c.HelperKey {
		return nil, bad
	}
	if c.Startup < 5 || c.Startup > 900 || c.Timeout < 10 || c.Timeout > 7200 {
		return nil, errors.New("Check startup and request limits")
	}
	ip, err := netip.ParseAddr(c.Helper)
	if err != nil || !ip.Is4() || (!ip.IsPrivate() && !tail.Contains(ip)) {
		return nil, errors.New("Use the Windows LAN or Tailscale IPv4 address")
	}
	g := newGateway(c.Helper+":18082", c.ClientKey, c.HelperKey)
	g.bridge = true
	if ip.IsPrivate() || c.Certificate != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(c.Certificate)) || strings.Contains(c.Certificate, "PRIVATE KEY") {
			return nil, errors.New("A LAN connection requires the helper's public PEM certificate")
		}
		g.target.Scheme = "https"
		g.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	g.startLimit = time.Duration(c.Startup) * time.Second
	g.requestLimit = time.Duration(c.Timeout) * time.Second
	if c.MAC != "" || c.Broadcast != "" {
		p := packet{c.MAC, c.Broadcast}
		if _, _, err := p.parse(); err != nil {
			return nil, err
		}
		g.wake = func() error { return requestWake(a.socket, p) }
	}
	return g, nil
}
func (a *application) configure(c settings, save bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.ClientKey == "" {
		c.ClientKey = a.config.ClientKey
	}
	if c.HelperKey == "" && c.Helper == a.config.Helper && c.Certificate == a.config.Certificate {
		c.HelperKey = a.config.HelperKey
	}
	g, e := a.prepare(c)
	if e != nil {
		return e
	}
	if save {
		if old := a.current.Load(); old != nil && old.active.Load() > 0 {
			return errors.New("Wait until current requests finish")
		}
		path := filepath.Join(a.dir, "settings.json")
		data, _ := json.Marshal(c)
		temp, e := os.CreateTemp(a.dir, ".settings-")
		if e != nil {
			return errors.New("Cannot write the settings directory")
		}
		defer os.Remove(temp.Name())
		_, e = temp.Write(data)
		if e == nil {
			e = temp.Sync()
		}
		closeErr := temp.Close()
		if e != nil || closeErr != nil || os.Rename(temp.Name(), path) != nil {
			return errors.New("Could not save settings")
		}
	}
	a.config = c
	a.current.Store(g)
	return nil
}
func (a *application) load() error {
	b, e := os.ReadFile(filepath.Join(a.dir, "settings.json"))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	var c settings
	if e = json.Unmarshal(b, &c); e != nil {
		return e
	}
	return a.configure(c, false)
}
func (a *application) api(w http.ResponseWriter, r *http.Request) {
	g := a.current.Load()
	if g == nil {
		fail(w, r, 503, "Finish setup in the Glimmer dashboard")
		return
	}
	g.ServeHTTP(w, r)
}
func (a *application) admin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'")
	if r.URL.Path == "/" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
		return
	}
	// No cookies, cross-origin requests or CORS preflights. Other containers can
	// reach this port directly, independently of Umbrel's browser login.
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Method == "OPTIONS" ||
		a.password == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Glimmer-Password")), []byte(a.password)) != 1 {
		http.Error(w, "Enter the app password shown in Umbrel", 401)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/overview":
		a.mu.Lock()
		c := a.config
		g := a.current.Load()
		a.mu.Unlock()
		c.ClientKey = ""
		c.HelperKey = ""
		snapshot := map[string]any{"settings": c, "configured": g != nil}
		if g != nil {
			snapshot["last"] = g.observed.Load()
			snapshot["requests"] = g.requests.Load()
			snapshot["active"] = g.active.Load()
			snapshot["errors"] = g.failures.Load()
			snapshot["conflicts"] = g.conflicts.Load()
			snapshot["wakes"] = g.wakes.Load()
			snapshot["activity"] = g.last.Load()
			snapshot["readyMS"] = g.readyMS.Load()
		}
		reply(w, 200, snapshot)
	case r.Method == "POST" && r.URL.Path == "/settings":
		var c settings
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		d.DisallowUnknownFields()
		if r.Header.Get("Content-Type") != "application/json" || d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
			http.Error(w, "Invalid settings", 400)
			return
		}
		if e := a.configure(c, true); e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		reply(w, 200, map[string]bool{"saved": true})
	case r.Method == "POST" && r.URL.Path == "/check":
		g := a.current.Load()
		if g == nil {
			http.Error(w, "Save the settings first", 409)
			return
		}
		ctx, stop := context.WithTimeout(r.Context(), 4*time.Second)
		defer stop()
		code, _, err := g.control(ctx, "GET", "/control/status")
		if err != nil || code != 200 {
			http.Error(w, "Helper unavailable. Check the address, certificate, access key and Windows listener.", 503)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	default:
		http.NotFound(w, r)
	}
}
func runApp() {
	a := &application{dir: "/data", password: os.Getenv("APP_PASSWORD"), socket: "/run/glimmer/wake.sock"}
	if len(a.password) < 8 {
		log.Fatal("Missing app password")
	}
	if e := a.load(); e != nil {
		log.Fatal("Cannot read saved settings")
	}
	serve := func(addr string, h http.HandlerFunc) {
		s := http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768}
		log.Fatal(s.ListenAndServe())
	}
	go serve("0.0.0.0:18081", a.api)
	serve("0.0.0.0:8080", a.admin)
}

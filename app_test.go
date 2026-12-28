package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sample() settings {
	return settings{Helper: "100.80.1.1", ClientKey: strings.Repeat("c", 32), HelperKey: strings.Repeat("h", 32), Startup: 180, Timeout: 1200}
}
func TestSetup(t *testing.T) {
	a := &application{dir: t.TempDir(), password: "example-password"}
	c := sample()
	visit := func(endpoint, password string, body any, code int) string {
		b, _ := json.Marshal(body)
		method := "GET"
		if body != nil {
			method = "POST"
		}
		r := httptest.NewRequest(method, endpoint, bytes.NewReader(b))
		r.Header.Set("X-Glimmer-Password", password)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.admin(w, r)
		if w.Code != code {
			t.Fatal(endpoint, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	visit("/overview", "", nil, 401)
	visit("/settings", c.ClientKey, c, 401)
	visit("/settings", a.password, c, 200)
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "10.0.2.1", "8.8.8.8", "example.com", "::1"} {
		changed := c
		changed.Helper = ip
		visit("/settings", a.password, changed, 400)
	}
	if s := visit("/overview", a.password, nil, 200); strings.Contains(s, c.ClientKey) || strings.Contains(s, c.HelperKey) || !strings.Contains(s, c.Helper) {
		t.Fatal("invalid snapshot")
	}
	changed := c
	changed.ClientKey = ""
	changed.HelperKey = ""
	changed.Timeout = 720
	visit("/settings", a.password, changed, 200)
	changed.Helper = "100.80.1.2"
	visit("/settings", a.password, changed, 400)
	restored := &application{dir: a.dir, password: a.password}
	if err := restored.load(); err != nil || restored.config.Timeout != 720 || restored.config.HelperKey != c.HelperKey {
		t.Fatal("config did not persist")
	}
	for addr, code := range map[string]int{"172.24.0.9:5000": 200, "192.0.2.15:8080": 403} {
		r := httptest.NewRequest("GET", "/v1/models", nil)
		r.RemoteAddr = addr
		r.Header.Set("Authorization", "Bearer "+c.ClientKey)
		w := httptest.NewRecorder()
		restored.api(w, r)
		if w.Code != code {
			t.Fatal(addr, w.Code)
		}
	}
	if restored.current.Load().observed.Load() != nil {
		t.Fatal("discovery contacted Windows")
	}
}
func TestLANCertificate(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/control/status" || r.Header.Get("Authorization") != "Bearer "+sample().HelperKey {
			t.Error("wrong credentials or path")
		}
		w.Header().Set("X-Glimmer-State", "ready")
	}))
	defer s.Close()
	c := sample()
	c.Helper = "10.0.1.1"
	c.Certificate = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
	a := new(application)
	g, e := a.prepare(c)
	if e != nil || g.target.Scheme != "https" {
		t.Fatal("TLS not configured")
	}
	tr := g.client.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return net.Dial("tcp", s.Listener.Addr().String())
	}
	if _, _, e := g.control(t.Context(), "GET", "/control/status"); e == nil {
		t.Fatal("wrong IP accepted")
	}
	g.target.Host = s.Listener.Addr().String()
	if g.start(t.Context()) != "" || g.observed.Load().State != "ready" {
		t.Fatal("trusted local server failed")
	}
}
func TestWakeSocket(t *testing.T) {
	p := packet{"02:00:00:00:00:01", "10.2.1.255"}
	for _, v := range []packet{{"xx", p.Broadcast}, {p.MAC, "8.8.8.255"}, {p.MAC, "10.0.0.4"}} {
		if _, _, err := v.parse(); err == nil {
			t.Fatal(v)
		}
	}
	path := filepath.Join(t.TempDir(), "w")
	l, e := net.Listen("unix", path)
	if e != nil {
		if os.PathSeparator == '\\' {
			t.Skip("Unix sockets unavailable on this Windows test path")
		}
		t.Fatal(e)
	}
	defer l.Close()
	go func() {
		c, e := l.Accept()
		if e == nil {
			handleWake(c, func(m net.HardwareAddr, ip netip.Addr) bool { return m.String() == p.MAC && ip.String() == p.Broadcast })
		}
	}()
	if e := requestWake(path, p); e != nil {
		t.Fatal(e)
	}
}
func TestLocalPreview(t *testing.T) {
	if os.Getenv("GLIMMER_PREVIEW") != "1" {
		t.Skip("opt-in dashboard preview")
	}
	a := &application{dir: t.TempDir(), password: "preview-only"}
	s := http.Server{Addr: "127.0.0.1:18188", Handler: http.HandlerFunc(a.admin)}
	time.AfterFunc(5*time.Minute, func() { s.Close() })
	if e := s.ListenAndServe(); e != http.ErrServerClosed {
		t.Fatal(e)
	}
}

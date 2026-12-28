package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const prompt = `{"model":"glimmer","stream":true,"messages":[{"role":"user","content":"synthetic"}]}`

func request(path string) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(prompt))
	r.RemoteAddr = "127.0.0.1:1000"
	r.Header.Set("X-Api-Key", "client")
	return r
}
func TestPrivateAndNoWake(t *testing.T) {
	for _, bad := range [][2]string{{"0.0.0.0:80", "172.30.0.2"}, {"172.30.0.1:8080", ""}, {"172.30.0.1:8080", "1.2.3.4"}, {"100.64.1.1:1234", "192.168.1.1"}} {
		if _, _, err := listener(bad[0], bad[1]); err == nil {
			t.Fatal(bad)
		}
	}
	if _, _, err := listener("172.30.0.1:18081", "172.30.0.4"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"0.0.0.0:80", "1.1.1.1:80", "example.test:80", "127.0.0.1:0"} {
		if _, e := endpoint(s); e == nil {
			t.Fatal(s)
		}
	}
	g := newGateway("127.0.0.1:1", "client", "helper")
	g.wake = func() error { t.Error("unexpected wake"); return nil }
	for _, tc := range []struct {
		path, method, remote, key string
		want                      int
	}{
		{"/health", "GET", "127.0.0.1:1", "", 200}, {"/v1/models", "GET", "127.0.0.1:1", "client", 200},
		{"/status", "GET", "127.0.0.1:1", "client", 200}, {"/v1/models/glimmer", "GET", "127.0.0.1:1", "client", 200},
		{"/control/ready", "POST", "127.0.0.1:1", "client", 404}, {"/v1/unload", "POST", "127.0.0.1:1", "client", 404},
		{"/v1/messages", "POST", "127.0.0.1:1", "bad", 401}, {"/v1/messages", "POST", "192.0.2.1:10", "client", 403},
	} {
		r := request(tc.path)
		r.Method = tc.method
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Api-Key", tc.key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatal(tc, w.Code)
		}
	}
}
func TestFreshDialForWakeProbe(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.Close {
			t.Error("must not reuse a pre-sleep connection")
		}
		w.Header().Set("X-Glimmer-State", "ready")
	}))
	defer s.Close()
	g := newGateway(s.Listener.Addr().String(), "client", "helper")
	for range 2 {
		if reason := g.ensure(t.Context()); reason != "" {
			t.Fatal(reason)
		}
	}
}
func TestStreamFlushAndCancel(t *testing.T) {
	cancelled := make(chan struct{})
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/control/status" {
			w.Header().Set("X-Glimmer-State", "ready")
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(4 * time.Second):
		}
	}))
	defer helper.Close()
	g := newGateway(helper.Listener.Addr().String(), "client", "internal")
	api := httptest.NewServer(g)
	defer api.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "POST", api.URL+"/v1/messages", strings.NewReader(prompt))
	r.Header.Set("X-Api-Key", "client")
	res, err := api.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("data: first\n\n"))
	_, err = io.ReadFull(res.Body, buf)
	if err != nil || string(buf) != "data: first\n\n" {
		t.Fatal("stream was buffered or modified", err)
	}
	cancel()
	res.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("disconnect not propagated")
	}
}
func TestMagicPacketLocalOnly(t *testing.T) {
	c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	mac := net.HardwareAddr{2, 1, 2, 3, 4, 5}
	if e = sendMagic(mac, c.LocalAddr().(*net.UDPAddr)); e != nil {
		t.Fatal(e)
	}
	c.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 128)
	n, _, e := c.ReadFromUDP(buf)
	if e != nil || n != 102 || !bytes.Equal(buf[:6], bytes.Repeat([]byte{255}, 6)) || !bytes.Equal(buf[6:n], bytes.Repeat(mac, 16)) {
		t.Fatal(n, e)
	}
}
func TestColdBurstAndCancellation(t *testing.T) {
	// Reserve a local address and simulate a sleeping PC without sending a LAN packet.
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := l.Addr().String()
	l.Close()
	g := newGateway(addr, "client", "helper")
	g.poll = 10 * time.Millisecond
	g.startLimit = 3 * time.Second
	var wakes, starts, served atomic.Int32
	woke := make(chan struct{}, 8)
	g.wake = func() error { wakes.Add(1); woke <- struct{}{}; return nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	send := func(ctx context.Context) int {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, request("/v1/messages").WithContext(ctx))
		return w.Code
	}
	first := make(chan int, 1)
	go func() { first <- send(ctx) }()
	select {
	case <-woke:
	case <-time.After(time.Second):
		t.Fatal("no wake")
	}
	results := make(chan int, 5)
	for range 5 {
		go func() { results <- send(context.Background()) }()
	}
	until := time.Now().Add(time.Second)
	for {
		g.mu.Lock()
		joined := g.flight != nil && g.flight.waiters == 6
		g.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(until) {
			t.Fatal("did not share startup")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if <-first != 503 {
		t.Fatal("first client")
	}
	l, e = net.Listen("tcp4", addr)
	if e != nil {
		t.Fatal(e)
	}
	s := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer helper" || r.Header.Get("X-Api-Key") != "" {
			t.Error("credential leak")
		}
		switch r.URL.Path {
		case "/control/status":
			w.Header().Set("X-Glimmer-State", "stopped")
		case "/control/ready":
			starts.Add(1)
			w.Header().Set("X-Glimmer-State", "ready")
		case "/v1/messages":
			served.Add(1)
			v, _ := io.ReadAll(r.Body)
			if string(v) != prompt {
				t.Error("body changed")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: synthetic\n\n")
		default:
			t.Error("bad route")
		}
	})}
	go s.Serve(l)
	defer s.Close()
	for range 5 {
		if v := <-results; v != 200 {
			t.Fatal(v)
		}
	}
	if wakes.Load() != 1 || starts.Load() != 1 || served.Load() != 5 || g.active.Load() != 0 {
		t.Fatal("invalid counters")
	}
}
func TestTimeoutGamingAndNoReplay(t *testing.T) {
	for _, mode := range []string{"gaming", "startup", "request", "error"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/control/status" {
					if mode == "gaming" {
						w.Header().Set("X-Glimmer-State", "gaming")
						return
					}
					if mode == "startup" {
						time.Sleep(180 * time.Millisecond)
						return
					}
					w.Header().Set("X-Glimmer-State", "ready")
					return
				}
				hits.Add(1)
				io.Copy(io.Discard, r.Body)
				if mode == "request" {
					time.Sleep(180 * time.Millisecond)
					return
				}
				w.WriteHeader(503)
			}))
			defer s.Close()
			g := newGateway(s.Listener.Addr().String(), "client", "helper")
			g.startLimit = 80 * time.Millisecond
			g.requestLimit = 80 * time.Millisecond
			w := httptest.NewRecorder()
			g.ServeHTTP(w, request("/v1/chat/completions"))
			expected := 503
			if mode == "startup" || mode == "request" {
				expected = 504
			}
			n := int32(1)
			if mode == "startup" || mode == "gaming" {
				n = 0
			}
			if w.Code != expected || hits.Load() != n {
				t.Fatal(w.Code, hits.Load())
			}
		})
	}
}

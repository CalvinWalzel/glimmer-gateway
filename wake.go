package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"time"
)

type packet struct{ MAC, Broadcast string }

func (p packet) parse() (net.HardwareAddr, netip.Addr, error) {
	m, e := net.ParseMAC(p.MAC)
	ip, err := netip.ParseAddr(p.Broadcast)
	if e != nil || len(m) != 6 || m[0]&1 != 0 || m.String() == "00:00:00:00:00:00" || err != nil || !ip.Is4() || !ip.IsPrivate() || ip.As4()[3]&3 != 3 {
		return nil, netip.Addr{}, errors.New("Enter a wired MAC and a private LAN broadcast address, or leave both empty")
	}
	return m, ip, nil
}
func requestWake(path string, p packet) error {
	c, e := net.DialTimeout("unix", path, time.Second)
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if e = json.NewEncoder(c).Encode(p); e != nil {
		return e
	}
	var ok bool
	if json.NewDecoder(c).Decode(&ok) != nil || !ok {
		return errors.New("wake unavailable")
	}
	return nil
}

// Only this companion joins the host network. It has no TCP or UDP listener,
// receives no API credentials and can only emit a magic packet to a local broadcast.
func localBroadcast(ip netip.Addr) bool {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		prefix, e := netip.ParsePrefix(a.String())
		if e != nil || !prefix.Addr().Is4() || !prefix.Contains(ip) || prefix.Bits() > 30 {
			continue
		}
		b := ip.As4()
		for i := prefix.Bits(); i < 32; i++ {
			b[i/8] |= 1 << (7 - i%8)
		}
		if netip.AddrFrom4(b) == ip {
			return true
		}
	}
	return false
}
func handleWake(c net.Conn, send func(net.HardwareAddr, netip.Addr) bool) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	var p packet
	if json.NewDecoder(io.LimitReader(c, 256)).Decode(&p) != nil {
		return
	}
	m, ip, e := p.parse()
	json.NewEncoder(c).Encode(e == nil && send(m, ip))
}
func runWake() {
	const path = "/run/glimmer/wake.sock"
	if s, e := os.Lstat(path); e == nil && s.Mode()&os.ModeSocket != 0 {
		os.Remove(path)
	}
	l, e := net.Listen("unix", path)
	if e != nil {
		log.Fatal(e)
	}
	defer l.Close()
	if os.Chmod(path, 0600) != nil {
		log.Fatal("Cannot protect wake socket")
	}
	var last time.Time
	for {
		c, e := l.Accept()
		if e != nil {
			log.Fatal(e)
		}
		handleWake(c, func(m net.HardwareAddr, ip netip.Addr) bool {
			if !localBroadcast(ip) || time.Since(last) < time.Second {
				return false
			}
			last = time.Now()
			return sendMagic(m, &net.UDPAddr{IP: ip.AsSlice(), Port: 9}) == nil
		})
	}
}

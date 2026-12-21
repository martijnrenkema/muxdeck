package server

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A phone on Tailscale that sleeps for a few minutes comes back to a tunnel
// that is stuck for 15 seconds. WireGuard keys live 180 seconds. This side
// drops an expired one on time; the phone's clock seems to stand still while
// it sleeps, so it goes on using the key and only asks for a new one after 15
// seconds without an answer. Nothing the page does can get through before.
//
// This side can ask as well: any packet to the phone after the key expired
// starts a new handshake, and a phone with its screen off answers it. So for
// an hour after a phone's last terminal closed, one empty datagram goes out
// each time its key has expired: one every three minutes.
type warmer struct {
	keyLife time.Duration // WireGuard's REJECT_AFTER_TIME
	settle  time.Duration // how long an answer may take
	retry   time.Duration // pause when none came; WireGuard itself tries for 90s
	total   time.Duration

	handshakes func() (map[netip.Addr]time.Time, error)
	poke       func(netip.Addr)

	mu    sync.Mutex
	peers map[netip.Addr]*warmPeer
}

type warmPeer struct {
	open int           // terminals this device has open
	stop chan struct{} // ends the run in progress, nil without one
}

func newWarmer() *warmer {
	return &warmer{
		keyLife:    180 * time.Second,
		settle:     2 * time.Second,
		retry:      time.Minute,
		total:      time.Hour,
		handshakes: tailscaleHandshakes,
		poke:       pokePeer,
		peers:      map[netip.Addr]*warmPeer{},
	}
}

var phoneUA = regexp.MustCompile(`Android|iPhone|iPad`)

// tailnetPhone is the tailnet address of the phone behind a request that
// `tailscale serve` passed on, or the zero Addr.
func tailnetPhone(r *http.Request) netip.Addr {
	if !phoneUA.MatchString(r.UserAgent()) {
		return netip.Addr{}
	}
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	addr := from.Addr().Unmap()
	if addr.IsLoopback() {
		hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if addr, err = netip.ParseAddr(strings.TrimSpace(hops[len(hops)-1])); err != nil {
			return netip.Addr{}
		}
	}
	for _, p := range []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"} {
		if netip.MustParsePrefix(p).Contains(addr) {
			return addr
		}
	}
	return netip.Addr{}
}

// viewing notes an open terminal; the returned func, its end.
func (w *warmer) viewing(r *http.Request) func() {
	addr := tailnetPhone(r)
	if !addr.IsValid() {
		return func() {}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.peers[addr]
	if p == nil {
		p = &warmPeer{}
		w.peers[addr] = p
	}
	p.open++
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if p.open--; p.open == 0 {
			p.stop = make(chan struct{})
			go w.keep(addr, p.stop)
		}
	}
}

func (w *warmer) keep(addr netip.Addr, stop <-chan struct{}) {
	end := time.After(w.total)
	pause := func(d time.Duration) bool {
		select {
		case <-stop:
			return false
		case <-end:
			return false
		case <-time.After(d):
			return true
		}
	}
	renewed, missed := 0, 0
	defer func() {
		if renewed+missed > 0 {
			log.Printf("warm: %s: tunnel key renewed %d times while away, %d without an answer", addr, renewed, missed)
		}
	}()
	for {
		all, err := w.handshakes()
		last, known := all[addr]
		if err != nil || !known {
			return // no tailscale here, or not a peer of this machine
		}
		if left := w.keyLife - time.Since(last); left > 0 {
			if !pause(left + 200*time.Millisecond) {
				return
			}
			continue // the phone may have renewed it meanwhile
		}
		w.poke(addr)
		if !pause(w.settle) {
			return
		}
		if all, err = w.handshakes(); err == nil && all[addr].After(last) {
			renewed++
			continue
		}
		missed++
		if !pause(w.retry) {
			return
		}
	}
}

func tailscaleHandshakes() (map[netip.Addr]time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return nil, err
	}
	var st struct {
		Peer map[string]struct {
			TailscaleIPs  []netip.Addr
			LastHandshake time.Time
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, err
	}
	m := map[netip.Addr]time.Time{}
	for _, p := range st.Peer {
		for _, ip := range p.TailscaleIPs {
			m[ip] = p.LastHandshake
		}
	}
	return m, nil
}

// pokePeer sends an empty datagram to the discard port. Only that it leaves
// through the tunnel matters, not that anyone reads it.
func pokePeer(addr netip.Addr) {
	c, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 9)))
	if err != nil {
		return
	}
	defer c.Close()
	c.Write(nil)
}

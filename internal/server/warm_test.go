package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"
)

const androidUA = "Mozilla/5.0 (Linux; Android 16) Chrome/140 Mobile"

func phoneRequest(remote, forwarded, ua string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = remote
	r.Header.Set("User-Agent", ua)
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	return r
}

func TestTailnetPhone(t *testing.T) {
	for _, c := range []struct{ remote, forwarded, ua, want string }{
		{"127.0.0.1:5000", "100.100.1.2", androidUA, "100.100.1.2"},
		{"127.0.0.1:5000", "8.8.8.8, 100.100.1.2", androidUA, "100.100.1.2"},
		{"100.100.1.2:5000", "", androidUA, "100.100.1.2"},
		// Only the local proxy's word counts, and only for the tailnet.
		{"100.100.1.2:5000", "100.100.9.9", androidUA, "100.100.1.2"},
		{"192.168.1.5:5000", "100.100.1.2", androidUA, ""},
		{"127.0.0.1:5000", "192.168.1.5", androidUA, ""},
		{"127.0.0.1:5000", "", androidUA, ""},
		{"127.0.0.1:5000", "100.100.1.2", "Mozilla/5.0 (Macintosh)", ""},
	} {
		got := tailnetPhone(phoneRequest(c.remote, c.forwarded, c.ua))
		if (got.IsValid() && got.String() != c.want) || (!got.IsValid() && c.want != "") {
			t.Errorf("%s via %q: got %v, want %q", c.remote, c.forwarded, got, c.want)
		}
	}
}

func TestWarmerRenewsExpiredKeysOnlyWhileAway(t *testing.T) {
	addr := netip.MustParseAddr("100.100.1.2")
	var mu sync.Mutex
	last, pokes := time.Now(), 0
	w := newWarmer()
	w.keyLife, w.settle, w.retry, w.total = 100*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond, time.Minute
	w.handshakes = func() (map[netip.Addr]time.Time, error) {
		mu.Lock()
		defer mu.Unlock()
		return map[netip.Addr]time.Time{addr: last}, nil
	}
	w.poke = func(a netip.Addr) {
		mu.Lock()
		defer mu.Unlock()
		if a != addr {
			t.Errorf("poked %v", a)
		}
		if time.Since(last) < w.keyLife {
			t.Error("poked while the key was still good")
		}
		pokes++
		last = time.Now()
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return pokes }

	r := phoneRequest("127.0.0.1:5000", addr.String(), androidUA)
	a, b := w.viewing(r), w.viewing(r)
	a()
	time.Sleep(400 * time.Millisecond)
	if n := count(); n != 0 {
		t.Fatalf("%d packets while a terminal was open", n)
	}
	b()
	time.Sleep(1100 * time.Millisecond)
	n := count()
	if n < 2 || n > 5 {
		t.Fatalf("%d packets in 1.1s away, want one per expired key", n)
	}
	defer w.viewing(r)()
	time.Sleep(50 * time.Millisecond)
	n = count()
	time.Sleep(500 * time.Millisecond)
	if count() != n {
		t.Fatal("went on after the phone was back")
	}
}

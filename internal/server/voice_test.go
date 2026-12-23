package server

import (
	"testing"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/voice"
)

func TestVoiceKey(t *testing.T) {
	for in, want := range map[string]string{
		`{}`:                         "",
		`nonsense`:                   "",
		`{"voiceEnabled":true}`:      "hold",
		`{"voice":{"mode":"tap"}}`:   "",
		`{"voice":{"enabled":true}}`: "hold",
		`{"voice":{"enabled":true,"mode":"tap"}}`:                       "tap",
		`{"voiceEnabled":true,"voice":{"enabled":false,"mode":"hold"}}`: "",
	} {
		if got := parseVoiceKey([]byte(in)); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

var (
	listening = map[string]voiceUse{"a": {Use: voice.Use{Mic: true}, Agent: "claude-code"}}
	calling   = map[string]voiceUse{"a": {Use: voice.Use{Mic: true, Speaker: true}, Agent: "claude-code"}}
)

func newTestHub(vs ...*voiceViewer) *voiceHub {
	h := &voiceHub{viewers: map[*voiceViewer]bool{}}
	for _, v := range vs {
		v.wake = make(chan struct{}, 1)
		h.viewers[v] = true
	}
	return h
}

func TestVoiceGoesToThePageTypedIn(t *testing.T) {
	now := time.Now()
	mac := &voiceViewer{session: "a", page: "mac", typed: now.Add(-5 * time.Second)}
	phone := &voiceViewer{session: "a", page: "phone", typed: now.Add(-time.Second)}
	other := &voiceViewer{session: "b", page: "tablet", typed: now}
	h := newTestHub(mac, phone, other)
	h.update(listening, now)
	if h.state("a", "phone").Owner != "here" || h.state("a", "mac").Owner != "other" {
		t.Fatalf("owner = %q", h.owner)
	}
	// The call goes on when the speaker joins, wherever is typed meanwhile.
	mac.typed = now.Add(time.Second)
	h.update(calling, now.Add(2*time.Second))
	if h.owner != "phone" {
		t.Fatalf("owner moved to %q", h.owner)
	}
	h.take(mac)
	if h.owner != "mac" {
		t.Fatalf("owner after taking it = %q", h.owner)
	}
	h.take(other) // its session has nothing running
	if h.owner != "mac" {
		t.Fatalf("a page took a call of a session it does not show")
	}
	h.update(nil, now)
	if st := h.state("a", "mac"); h.owner != "" || st.Mic || st.Speaker || st.Owner != "" {
		t.Fatalf("after the end: owner %q, state %+v", h.owner, st)
	}
}

// Nobody typed there: some program started a call by itself. No page's
// microphone may open without a tap.
func TestVoiceNeedsRecentTyping(t *testing.T) {
	now := time.Now()
	idle := &voiceViewer{session: "a", page: "mac", typed: now.Add(-voiceTyped - time.Second)}
	never := &voiceViewer{session: "a", page: "phone"}
	h := newTestHub(idle, never)
	h.update(listening, now)
	if h.owner != "" {
		t.Fatalf("page %q was asked for its microphone", h.owner)
	}
	if st := h.state("a", "mac"); !st.Mic || st.Owner != "" {
		t.Fatalf("the page is not offered it: %+v", st)
	}
	h.take(idle)
	if h.owner != "mac" {
		t.Fatal("the user's tap was ignored")
	}
}

// The user types on a device with voice off, moments after using another one.
func TestVoiceTypingWithoutVoiceOpensNothing(t *testing.T) {
	now := time.Now()
	phone := &voiceViewer{session: "a", page: "phone", typed: now.Add(-3 * time.Second)}
	mac := &voiceViewer{session: "a", typed: now}
	h := newTestHub(phone, mac)
	h.update(listening, now)
	if h.owner != "" {
		t.Fatalf("typing elsewhere opened the microphone of %q", h.owner)
	}
}

func TestVoiceAudioOfAnotherPageEnds(t *testing.T) {
	now := time.Now()
	mac := &voiceViewer{session: "a", page: "mac", typed: now}
	phone := &voiceViewer{session: "a", page: "phone"}
	h := newTestHub(mac, phone)
	h.update(calling, now)
	k := &voiceSink{page: "mac", session: "a", out: make(chan []byte, 2), wake: make(chan struct{}, 1), done: make(chan struct{})}
	h.sink = k
	for i := byte(1); i <= 3; i++ {
		h.play([]byte{i}) // a socket that does not keep up
	}
	if a, b := <-k.out, <-k.out; a[0] != 2 || b[0] != 3 {
		t.Fatalf("kept %v %v, want the newest", a, b)
	}
	h.take(phone)
	select {
	case <-k.done:
	default:
		t.Fatal("the first page still sends its microphone")
	}
}

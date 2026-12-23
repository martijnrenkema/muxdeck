package server

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/josecarlosrivas/muxdeck/internal/subagent"
	"github.com/josecarlosrivas/muxdeck/internal/tmux"
	"github.com/josecarlosrivas/muxdeck/internal/voice"
)

// Claude Code's /voice listens to the microphone of the machine it runs on,
// and its calls talk through that machine's speaker. Here both are virtual
// (internal/voice), and the page the user is typing in stands in for them:
// when the Claude of a session starts to record, that page is told over its
// attach socket, opens the device's microphone and brings the audio over a
// socket of its own, for as long as Claude listens.
//
// What a page may be asked is narrow on purpose, since the browser remembers
// its permission: only for Claude Code itself, not for a command it runs,
// and only on the page that typed in that session a moment ago. Otherwise
// the page shows a button.

// Starting to record follows a key press; a page that typed longer ago than
// this did not ask for it.
const voiceTyped = 15 * time.Second

// voiceViewer is an attached page. Those without voice are known too: typing
// there must not open the microphone of a device that was used before it.
type voiceViewer struct {
	session string
	page    string // the browser page, the same for all its panes; "" without voice
	typed   time.Time
	wake    chan struct{}
}

type voiceHub struct {
	mu      sync.Mutex
	dev     *voice.Devices // nil: no voice on this machine
	uses    map[string]voice.Use
	viewers map[*voiceViewer]bool
	owner   string // the page whose microphone and speaker are used
	sink    *voiceSink
}

// voiceSink is the owner's audio socket.
type voiceSink struct {
	page    string
	session string
	out     chan []byte
	wake    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (k *voiceSink) close() { k.once.Do(func() { close(k.done) }) }

func nudge(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// voiceState is what a page hears about a session.
type voiceState struct {
	Type string `json:"type"` // "voice"
	// Key is how Claude's dictation key works: "hold", "tap" or "" for off.
	Key     string `json:"key"`
	Mic     bool   `json:"mic"`
	Speaker bool   `json:"speaker"`
	Owner   string `json:"owner"` // "here", "other" or "" for nobody
}

// StartVoice creates the devices. Without PipeWire everything else works as
// before and pages show no voice controls.
func (s *Server) StartVoice(name string) {
	dev, err := voice.New(name)
	if err != nil {
		log.Printf("voice: off: %v", err)
		return
	}
	h := &s.voice
	dev.OnChange = func(pids map[int]voice.Use) {
		uses := map[string]voice.Use{}
		for pid, u := range pids {
			if name := s.claudeSession(pid); name != "" {
				was := uses[name]
				uses[name] = voice.Use{Mic: was.Mic || u.Mic, Speaker: was.Speaker || u.Speaker}
			}
		}
		h.update(uses, time.Now())
	}
	dev.OnSpeaker = h.play
	h.mu.Lock()
	h.dev = dev
	h.mu.Unlock()
	dev.Start()
}

// claudeSession is the tmux session of the Claude Code that pid belongs to,
// or "" when pid is something else. A call runs in a helper process of the
// same program; a command Claude runs is another program and does not count.
func (s *Server) claudeSession(pid int) string {
	paneOf := map[int]string{}
	for name, pids := range tmux.PanePIDs() {
		for _, p := range pids {
			paneOf[p] = name
		}
	}
	name := subagent.AncestorPane(pid, paneOf)
	if name == "" || !s.subs.IsClaude(pid) {
		return ""
	}
	return name
}

// update takes in which sessions' Claude has the devices open.
func (h *voiceHub) update(uses map[string]voice.Use, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, u := range uses {
		if h.uses[name] == u {
			continue
		}
		if h.uses[name] == (voice.Use{}) {
			// The page typed in last gets it, if it has voice. One that
			// already carries another session's call keeps that when nobody
			// typed here.
			var by *voiceViewer
			for v := range h.viewers {
				if v.session == name && now.Sub(v.typed) < voiceTyped && (by == nil || v.typed.After(by.typed)) {
					by = v
				}
			}
			if by != nil && by.page != "" {
				h.own(by.page)
			}
		}
		log.Printf("voice: %s: microphone %v, speaker %v, page %q", name, u.Mic, u.Speaker, h.owner)
	}
	for name := range h.uses {
		if uses[name] == (voice.Use{}) {
			log.Printf("voice: %s: done", name)
		}
	}
	h.uses = uses
	if len(uses) == 0 {
		h.own("")
		if h.dev != nil {
			h.dev.Flush()
		}
	}
	h.tell()
}

// own makes page the one whose devices are used, and ends another's audio.
func (h *voiceHub) own(page string) {
	h.owner = page
	if h.sink != nil && h.sink.page != page {
		h.sink.close()
		h.sink = nil
	}
}

func (h *voiceHub) tell() {
	for v := range h.viewers {
		nudge(v.wake)
	}
	if h.sink != nil {
		nudge(h.sink.wake)
	}
}

func (h *voiceHub) state(session, page string) voiceState {
	key := claudeVoiceKey()
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.uses[session]
	st := voiceState{Type: "voice", Key: key, Mic: u.Mic, Speaker: u.Speaker}
	switch h.owner {
	case "":
	case page:
		st.Owner = "here"
	default:
		st.Owner = "other"
	}
	return st
}

func (h *voiceHub) arrive(v *voiceViewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.viewers == nil {
		h.viewers = map[*voiceViewer]bool{}
	}
	h.viewers[v] = true
}

// join says that v's page can lend its devices, and keeps it posted over its
// attach socket until gone closes. An empty page takes that back: the user
// switched voice off there.
func (h *voiceHub) join(v *voiceViewer, page string, send func(int, []byte) error, gone <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dev == nil || len(page) > 64 {
		return
	}
	if page == "" && v.page != "" && h.owner == v.page {
		h.own("")
		h.tell()
	}
	v.page = page
	if page == "" {
		return
	}
	if v.wake == nil {
		v.wake = make(chan struct{}, 1)
		go h.post(v, send, gone)
	}
	nudge(v.wake)
}

func (h *voiceHub) post(v *voiceViewer, send func(int, []byte) error, gone <-chan struct{}) {
	for {
		select {
		case <-v.wake:
			h.mu.Lock()
			page := v.page
			h.mu.Unlock()
			if page == "" {
				continue
			}
			b, _ := json.Marshal(h.state(v.session, page))
			if send(websocket.TextMessage, b) != nil {
				return
			}
		case <-gone:
			return
		}
	}
}

func (h *voiceHub) leave(v *voiceViewer) {
	h.mu.Lock()
	delete(h.viewers, v)
	h.mu.Unlock()
}

func (h *voiceHub) typed(v *voiceViewer) {
	h.mu.Lock()
	v.typed = time.Now()
	h.mu.Unlock()
}

// take moves the running dictation or call to v's page: its user asked.
func (h *voiceHub) take(v *voiceViewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if v.page == "" || h.uses[v.session] == (voice.Use{}) {
		return
	}
	log.Printf("voice: %s: taken by page %q", v.session, v.page)
	h.own(v.page)
	h.tell()
}

// play passes what Claude says to the owner. A socket that falls behind
// loses the oldest audio, not the newest.
func (h *voiceHub) play(frame []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sink == nil || !h.uses[h.sink.session].Speaker {
		return
	}
	for {
		select {
		case h.sink.out <- frame:
			return
		default:
		}
		select {
		case <-h.sink.out:
		default:
		}
	}
}

// handleVoice is the owner's audio socket: binary frames are audio, both
// ways; text frames repeat the state, for a page whose pane has moved on to
// another session. A normal close means Claude is done.
func (s *Server) handleVoice(w http.ResponseWriter, r *http.Request) {
	h := &s.voice
	k := &voiceSink{page: r.URL.Query().Get("page"), session: r.PathValue("name"),
		out: make(chan []byte, 50), wake: make(chan struct{}, 1), done: make(chan struct{})}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	bye := func(code int, why string) {
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, why), time.Now().Add(time.Second))
	}
	h.mu.Lock()
	if h.dev == nil || k.page == "" || h.owner != k.page || h.uses[k.session] == (voice.Use{}) {
		h.mu.Unlock()
		bye(websocket.CloseNormalClosure, "not wanted")
		return
	}
	if h.sink != nil {
		h.sink.close() // the same page's previous socket
	}
	h.sink = k
	dev := h.dev
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.sink == k {
			h.sink = nil
		}
		h.mu.Unlock()
		k.close()
	}()
	k.wake <- struct{}{}
	go func() {
		defer conn.Close()
		for {
			conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			select {
			case f := <-k.out:
				if conn.WriteMessage(websocket.BinaryMessage, f) != nil {
					return
				}
			case <-k.wake:
				b, _ := json.Marshal(h.state(k.session, k.page))
				if conn.WriteMessage(websocket.TextMessage, b) != nil {
					return
				}
			case <-k.done:
				bye(websocket.CloseNormalClosure, "done")
				return
			}
		}
	}()
	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(conn, nil, stop)
	conn.SetReadLimit(64 << 10)
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if mt == websocket.BinaryMessage {
			select {
			case <-k.done:
				return
			default:
				dev.Mic(data)
			}
		}
	}
}

// claudeVoiceKey reads how the user set up dictation in Claude Code.
func claudeVoiceKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return ""
	}
	return parseVoiceKey(b)
}

func parseVoiceKey(settings []byte) string {
	var st struct {
		Voice *struct {
			Enabled bool   `json:"enabled"`
			Mode    string `json:"mode"`
		} `json:"voice"`
		Old bool `json:"voiceEnabled"`
	}
	if json.Unmarshal(settings, &st) != nil {
		return ""
	}
	switch {
	case st.Voice == nil && st.Old:
		return "hold"
	case st.Voice == nil || !st.Voice.Enabled:
		return ""
	case strings.EqualFold(st.Voice.Mode, "tap"):
		return "tap"
	}
	return "hold"
}

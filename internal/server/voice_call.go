package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/josecarlosrivas/muxdeck/internal/tmux"
)

// A voice call from one tap. The agent in the session decides how: Codex has
// a key that starts and ends one, Claude Code a command that has to be typed,
// around whatever the user had in the input already.

// How long an agent gets from the tap to opening the microphone.
const voiceStartWait = 15 * time.Second

// callFrom starts a call in the session v shows, and tells its page when that
// did not work. That it did, the page hears as for any other call.
func (s *Server) callFrom(v *voiceViewer, send func(int, []byte) error) {
	h := &s.voice
	h.mu.Lock()
	ready := h.dev != nil && v.page != "" && !h.starting[v.session]
	if ready {
		if h.starting == nil {
			h.starting = map[string]bool{}
		}
		h.starting[v.session] = true
	}
	h.mu.Unlock()
	if !ready {
		return
	}
	defer func() {
		h.mu.Lock()
		delete(h.starting, v.session)
		h.mu.Unlock()
	}()
	if err := s.startCall(v); err != nil {
		log.Printf("voice: %s: no call: %v", v.session, err)
		b, _ := json.Marshal(map[string]string{"type": "voice-call", "error": err.Error()})
		send(websocket.TextMessage, b)
	}
}

func (s *Server) startCall(v *voiceViewer) error {
	h := &s.voice
	if h.use(v.session).on() {
		h.take(v)
		return nil
	}
	pane, err := s.agentPane(v.session)
	if err != nil {
		return err
	}
	if pane.Command == "gemini" {
		return errors.New("Gemini has no voice calls")
	}
	// Every agent hears the same microphone: one call at a time.
	for _, name := range h.calls() {
		if err := s.hangUp(name); err != nil {
			return err
		}
		for i := 0; i < 30 && h.use(name).on(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if pane.InMode {
		if err := tmux.LeaveMode(pane.ID); err != nil {
			return err
		}
	}
	before, err := tmux.ScreenOf(pane.ID)
	if err != nil {
		return err
	}
	answer := func(screen string) string { return codexVoiceError(before, screen) }
	if pane.Command == "codex" {
		err = tmux.Keys(pane.ID, "F8")
	} else {
		answer = claudeCallAnswer
		err = s.typeClaudeCall(v.session, pane.ID)
	}
	if err != nil {
		return err
	}
	h.typed(v) // the tap asked for the microphone, on this page
	said := ""
	for t := time.Now(); time.Since(t) < voiceStartWait; time.Sleep(200 * time.Millisecond) {
		if h.use(v.session).on() {
			return nil
		}
		if screen, err := tmux.ScreenOf(pane.ID); err == nil {
			said = answer(screen)
		}
		if said != "" && time.Since(t) > 2*time.Second {
			break
		}
	}
	switch {
	case strings.Contains(said, "session locked"):
		return errors.New("Codex allows no voice while this computer is locked, unless it is started from muxdeck")
	case said != "":
		return errors.New(said)
	}
	return errors.New("the call did not start, the session may say why")
}

func (h *voiceHub) use(session string) voiceUse {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.uses[session]
}

func (h *voiceHub) calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for name, u := range h.uses {
		if u.call() {
			out = append(out, name)
		}
	}
	return out
}

// hangUp ends the call of a session, once: Codex's key would start one when
// there is none any more.
func (s *Server) hangUp(session string) error {
	h := &s.voice
	h.mu.Lock()
	u := h.uses[session]
	again := h.hungUp[session]
	if u.call() && time.Since(again) > 3*time.Second {
		if h.hungUp == nil {
			h.hungUp = map[string]time.Time{}
		}
		h.hungUp[session] = time.Now()
		again = time.Time{}
	}
	h.mu.Unlock()
	if !u.call() || !again.IsZero() {
		return nil
	}
	pane, err := s.agentPane(session)
	if err != nil {
		return err
	}
	if pane.InMode {
		if err := tmux.LeaveMode(pane.ID); err != nil {
			return err
		}
	}
	if u.Agent == "codex" {
		return tmux.Keys(pane.ID, "F8")
	}
	return tmux.Keys(pane.ID, "C-x", "h")
}

func (s *Server) handleHangUp(w http.ResponseWriter, r *http.Request) {
	if err := s.hangUp(r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const claudeCall = "/voice call"

// typeClaudeCall gives Claude Code its command for a call. Text that is in
// the input goes aside first (ctrl+s); Claude puts it back by itself after
// the command. Enter only follows once the input holds the command and
// nothing else, so it can never send or answer something else.
func (s *Server) typeClaudeCall(session, pane string) error {
	mu := promptLock(session)
	mu.Lock()
	defer mu.Unlock()
	if err := s.promptBlocked(session, pane); err != nil {
		return err
	}
	screen, err := tmux.StyledScreenOf(pane)
	if err != nil {
		return err
	}
	text, ok := claudeInput(screen)
	if !ok {
		return errors.New("Claude's input is not on screen")
	}
	if text != "" {
		if strings.Contains(screen, "draft stashed") {
			// There is room for one.
			return errors.New("send or clear the text in the input first")
		}
		if err := tmux.Keys(pane, "C-s"); err != nil {
			return err
		}
		if !inputBecomes(pane, "") {
			return errors.New("send or clear the text in the input first")
		}
	}
	if err := tmux.TypeTo(pane, claudeCall); err != nil {
		return err
	}
	if !inputBecomes(pane, claudeCall) {
		return errors.New("the input did not take " + claudeCall)
	}
	if err := s.promptBlocked(session, pane); err != nil {
		return err
	}
	return tmux.Enter(pane)
}

func inputBecomes(pane, want string) bool {
	for i := 0; i < 30; i++ {
		if screen, err := tmux.StyledScreenOf(pane); err == nil {
			if text, ok := claudeInput(screen); ok && text == want {
				return true
			}
		}
		time.Sleep(80 * time.Millisecond)
	}
	return false
}

// claudeInput is the text in Claude Code's input, from a styled screen: what
// stands after the prompt sign between two rules. Its grey suggestions do not
// count. false: no input on screen.
func claudeInput(styled string) (string, bool) {
	lines := strings.Split(styled, "\n")
	for i := range lines {
		lines[i] = withoutDim(lines[i])
	}
	rule := func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "───") }
	for i := len(lines) - 1; i > 0; i-- {
		first, ok := strings.CutPrefix(lines[i], "❯")
		if !ok || !rule(lines[i-1]) {
			continue
		}
		text := []string{first}
		for _, l := range lines[i+1:] {
			if rule(l) {
				return strings.TrimSpace(strings.ReplaceAll(strings.Join(text, "\n"), "\u00a0", " ")), true
			}
			text = append(text, l)
		}
	}
	return "", false
}

// withoutDim drops a line's escape sequences, and the text they make dim.
func withoutDim(line string) string {
	var b strings.Builder
	dim := false
	for {
		text, rest, more := strings.Cut(line, "\x1b[")
		if !dim {
			b.WriteString(text)
		}
		if !more {
			return b.String()
		}
		end := strings.IndexFunc(rest, func(r rune) bool { return r >= 0x40 && r <= 0x7e })
		if end < 0 {
			return b.String()
		}
		if rest[end] == 'm' {
			args := strings.Split(rest[:end], ";")
			for i := 0; i < len(args); i++ {
				switch args[i] {
				case "", "0", "22":
					dim = false
				case "2":
					dim = true
				case "38", "48", "58": // a colour: its numbers are not attributes
					if i+1 < len(args) && args[i+1] == "5" {
						i += 2
					} else {
						i += 4
					}
				}
			}
		}
		line = rest[end+1:]
	}
}

// claudeCallAnswer is what Claude Code says under the command when it did not
// start a call.
func claudeCallAnswer(screen string) string {
	screen = strings.ReplaceAll(screen, "\u00a0", " ")
	at := strings.LastIndex(screen, "❯ "+claudeCall+"\n")
	if at < 0 {
		return ""
	}
	_, said, ok := strings.Cut(screen[at:], "⎿")
	if !ok {
		return ""
	}
	said = paragraph(said)
	if strings.HasPrefix(said, "Started a call") {
		return ""
	}
	return said
}

// codexVoiceError is the error about voice that Codex shows on screen and did
// not show before.
func codexVoiceError(before, screen string) string {
	last := func(s string) (n int, text string) {
		for _, p := range strings.Split(s, "■ ")[1:] {
			if p = paragraph(p); strings.Contains(strings.ToLower(p), "voice") {
				n++
				text = p
			}
		}
		return n, text
	}
	was, _ := last(before)
	n, text := last(screen)
	if n <= was {
		return ""
	}
	return text
}

// paragraph joins the lines up to the first empty one.
func paragraph(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "───") {
			break
		}
		out = append(out, l)
	}
	return strings.Join(out, " ")
}

// offDesktop is the command that starts an agent, for use from a browser.
// Codex ends a voice call when the desktop it belongs to is locked, and takes
// any terminal with a display for part of it. A session here is not, so with
// voice on Codex gets no display.
func (s *Server) offDesktop(command string) string {
	h := &s.voice
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := strings.Fields(command); h.dev == nil || len(f) == 0 || f[0] != "codex" {
		return command
	}
	return "env -u DISPLAY -u WAYLAND_DISPLAY -u XDG_SESSION_ID " + command
}

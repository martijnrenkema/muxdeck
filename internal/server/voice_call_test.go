package server

import (
	"strings"
	"testing"

	"github.com/josecarlosrivas/muxdeck/internal/voice"
)

func TestClaudeInput(t *testing.T) {
	rule := "\x1b[38;2;136;136;136m" + strings.Repeat("─", 40) + "\x1b[39m"
	screen := func(input ...string) string {
		return strings.Join(append(append([]string{"\x1b[39m❯ an earlier prompt", "", rule}, input...), rule, "  ⏵⏵ auto mode on"), "\n")
	}
	for _, c := range []struct {
		name, in, want string
		ok             bool
	}{
		{"empty", screen("\x1b[39m❯\u00a0"), "", true},
		{"a draft", screen("\x1b[39m❯\u00a0mijn concept"), "mijn concept", true},
		{"a suggestion", screen("\x1b[39m❯\u00a0\x1b[2mTry \"how do I log an error?\"\x1b[0m"), "", true},
		{"half typed", screen("\x1b[39m❯\u00a0/voice call\x1b[2m [on|off]\x1b[22m"), "/voice call", true},
		{"a draft in colour 2", screen("❯\u00a0\x1b[38;5;2mgreen\x1b[39m \x1b[38;2;2;2;2mtext\x1b[39m"), "green text", true},
		{"two lines", screen("❯\u00a0one", "  two"), "one\n  two", true},
		{"shell mode", screen("\x1b[39m!\u00a0ls"), "", false},
		{"a menu", "Do it?\n❯ 1. Yes\n  2. No\n", "", false},
	} {
		if got, ok := claudeInput(c.in); got != c.want || ok != c.ok {
			t.Errorf("%s: %q %v, want %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestVoiceAnswers(t *testing.T) {
	for in, want := range map[string]string{
		"❯\u00a0/voice call\n  ⎿  Started a call with Claude.\n\n":                       "",
		"❯ /voice call\n  ⎿  Voice calls aren't available with\n     this login.\n\n✻ x": "Voice calls aren't available with this login.",
		"❯ /voice call\n": "",
		"❯ hello\n  ⎿  Voice calls aren't available.\n":                                        "",
		"❯ /voice call\n  ⎿  No login.\n\n❯ /voice call\n  ⎿  Started a call with Claude.\n\n": "",
	} {
		if got := claudeCallAnswer(in); got != want {
			t.Errorf("claude %q: %q, want %q", in, got, want)
		}
	}
	old := "■ Voice stopped because your\n  session locked.\n\n› Ask\n"
	if got := codexVoiceError(old, old); got != "" {
		t.Errorf("an old error is reported: %q", got)
	}
	if got := codexVoiceError(old, old+old); got != "Voice stopped because your session locked." {
		t.Errorf("codex: %q", got)
	}
	if got := codexVoiceError("", "■ Something else\n\n• Voice conversation started.\n"); got != "" {
		t.Errorf("codex, no error of voice: %q", got)
	}
}

func TestOffDesktop(t *testing.T) {
	s := &Server{}
	if got := s.offDesktop("codex"); got != "codex" {
		t.Errorf("without voice: %q", got)
	}
	s.voice.dev = &voice.Devices{}
	for in, want := range map[string]string{
		"":                "",
		"claude -n codex": "claude -n codex",
		"codex resume x":  "env -u DISPLAY -u WAYLAND_DISPLAY -u XDG_SESSION_ID codex resume x",
	} {
		if got := s.offDesktop(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

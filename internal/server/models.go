package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/push"
)

type modelPreferences struct {
	Revision  int               `json:"revision"`
	Preferred map[string]string `json:"preferred"`
}
type modelRegistry struct {
	mu      sync.Mutex
	dir     string
	prefs   modelPreferences
	sources map[string]benchmarkSnapshot
	running bool
	problem string
}

func (s *Server) startModels(dir string) {
	b := &s.models
	b.dir = dir
	b.prefs.Preferred = map[string]string{"coding": "Opus 5.5", "complex": "Fable 5.2", "frontend": "gpt-6.3-astra", "writing": "gpt-6.3-astra"}
	if raw, err := os.ReadFile(filepath.Join(dir, "model-preferences.json")); err == nil {
		var p modelPreferences
		if json.Unmarshal(raw, &p) == nil && p.Preferred != nil {
			b.prefs = p
		} else {
			b.problem = "Invalid model preferences. Check model-preferences.json."
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "benchmarks.json"))
	if json.Unmarshal(raw, &b.sources) != nil || b.sources == nil {
		b.sources = map[string]benchmarkSnapshot{}
	}
	go func() {
		for {
			s.refreshModels(false)
			time.Sleep(time.Hour)
		}
	}()
}

// Read again at refresh time so a key can be added without restarting.
func (b *modelRegistry) key() string {
	if k := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); k != "" {
		return k
	}
	raw, _ := os.ReadFile(filepath.Join(b.dir, "openrouter.key"))
	return strings.TrimSpace(string(raw))
}

func (s *Server) refreshModels(force bool) {
	b := &s.models
	b.mu.Lock()
	if b.running || b.dir == "" {
		b.mu.Unlock()
		return
	}
	key := b.key()
	var pending []string
	for source := range benchmarkURLs {
		if needsKey(source) && key == "" {
			continue
		}
		snap := b.sources[source]
		if force || snap.Error != "" || time.Since(snap.Fetched) >= 24*time.Hour {
			pending = append(pending, source)
		}
	}
	if len(pending) == 0 {
		b.mu.Unlock()
		return
	}
	b.running = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.running = false
		b.mu.Unlock()
		s.changes.bump()
	}()
	client := &http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, source := range pending {
		next, err := fetchBenchmark(context.Background(), client, source, key)
		b.mu.Lock()
		if err != nil {
			next = b.sources[source]
			next.Error = err.Error()
		} else {
			next.Fetched = time.Now().UTC()
		}
		b.sources[source] = next
		b.mu.Unlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.save("benchmarks.json", b.sources); err != nil {
		b.problem = "Could not save benchmark cache"
	}
}
func (b *modelRegistry) save(name string, v any) error {
	if b.dir == "" {
		return errors.New("model registry offline")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return push.WriteFileSync(filepath.Join(b.dir, name), raw)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	b := &s.models
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		b.mu.Lock()
		defer b.mu.Unlock()
		writeJSON(w, 200, map[string]any{"settings": b.prefs, "sources": b.sources, "configured": b.key() != "", "running": b.running, "error": b.problem})
		return
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" && r.Header.Get("Origin") == "" {
		writeJSON(w, 403, map[string]string{"error": "use the muxdeck dashboard"})
		return
	}
	var req struct {
		Action   string           `json:"action"`
		Settings modelPreferences `json:"settings"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil {
		http.Error(w, "bad request", 400)
		return
	}
	switch req.Action {
	case "refresh":
		s.refreshModels(true)
	case "save":
		p := req.Settings
		if p.Preferred == nil {
			http.Error(w, "missing preferences", 400)
			return
		}
		for skill, label := range p.Preferred {
			if !supportedSkill(skill) || modelID(label) == "" {
				writeJSON(w, 400, map[string]string{"error": "invalid skill or model name"})
				return
			}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if p.Revision != b.prefs.Revision {
			writeJSON(w, 409, map[string]string{"error": "preferences changed, reopen Models"})
			return
		}
		p.Revision++
		if err := b.save("model-preferences.json", p); err != nil {
			writeErr(w, err)
			return
		}
		b.prefs = p
		b.problem = ""
		s.changes.bump()
	default:
		http.Error(w, "unknown action", 400)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

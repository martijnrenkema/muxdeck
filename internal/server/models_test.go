package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestModelVersions(t *testing.T) {
	for label, id := range map[string]string{
		"Opus 5.5":        "anthropic/claude-opus-5.5",
		"Fable 5.2":       "anthropic/claude-fable-5-2",
		"Astra 6.3":       "openai/gpt-6.3-astra",
		"Claude 4.5 Opus": "Claude Opus 4.5",
	} {
		if modelID(label) == "" || modelID(label) != modelID(id) {
			t.Errorf("unmatched %s / %s", label, id)
		}
	}
	for _, other := range []string{"Opus 5.6", "Opus 5", "claude-opus-5-5-20261101", "opus-5.5-mini"} {
		if modelID("Opus 5.5") == modelID(other) {
			t.Fatal(other)
		}
	}
}

func TestModelRouting(t *testing.T) {
	d, _ := demoTeam()
	t1 := d.Teams[0]
	t1.Members[3].Role = "developer"
	reg := modelRegistry{prefs: modelPreferences{Preferred: map[string]string{"coding": "Opus 5.5", "complex": "Fable 5.2", "frontend": "Astra 6.3", "writing": "Astra 6.3"}}}
	all := map[string]capacity{
		"b": {Model: "claude-opus-5-5", Remaining: 58, Available: true},
		"c": {Model: "Fable 5.2", Remaining: 58, Available: true},
		"d": {Model: "gpt-6.3-astra", Remaining: 73, Available: true},
	}
	reg.profiles(all)
	for _, tc := range []struct{ text, skill, difficulty, want string }{
		{"Implementeer caching", "", "", "b"},
		{"Los de raceconditie op", "", "", "c"},
		{"Herschrijf de webtekst", "", "", "d"},
		{"Bouw de homepage", "", "", "d"},
		{"Investigate this", "coding", "extreme", "c"},
		{"CSS", "coding", "normal", "b"},
	} {
		r := teamRequest{Kind: "assign", To: "@auto", Text: tc.text, Skill: tc.skill, Difficulty: tc.difficulty}
		if got, err := d.route(&r, t1, all, false); err != nil || got != tc.want || !strings.Contains(r.routing, "preferred") {
			t.Error(tc, got, err, r.routing)
		}
	}
	r := teamRequest{Kind: "assign", To: "@auto", Skill: "frontend"}
	c := all["d"]
	c.Remaining = t1.Reserve
	all["d"] = c
	if got, e := d.route(&r, t1, all, false); e != nil || got == "d" {
		t.Fatal("preference bypassed reserve", got, e)
	}
	r.Skill = "typo"
	if _, e := d.route(&r, t1, all, false); e == nil {
		t.Fatal("invalid skill")
	}
}

func TestMixedScores(t *testing.T) {
	sw, err := parseBenchmarks(sweSource, []byte(`{"leaderboards":[{"name":"Verified","results":[
  {"agent":"other","model_display":"GPT 5","date":"2026-03-16","resolved":98},
  {"agent":"mini-SWE-agent","model_display":"GPT 5","date":"2026-03-16","resolved":70},
  {"agent":"mini-SWE-agent","model_display":"Claude 4.5 Opus","date":"2026-03-16","resolved":85}
 ]}]}`))
	if err != nil || len(sw.Results) != 2 {
		t.Fatal(sw, err)
	}
	aa, err := parseBenchmarks(analysisSource, []byte(`{"meta":{"as_of":"2026-11-09","citation":"credit"},"data":[
 {"source":"artificial-analysis","model_permaslug":"openai/gpt-5","intelligence_index":87,"coding_index":null,"multilingual_index":0},
 {"source":"artificial-analysis","model_permaslug":"anthropic/claude-opus-4-5","intelligence_index":60}
 ]}`))
	if err != nil || aa.Citation != "credit" || len(aa.Results) != 3 {
		t.Fatal(aa, err)
	}
	design, err := parseBenchmarks(designSource, []byte(`{"data":[
 {"source":"design-arena","arena":"models","category":"3d","model_permaslug":"openai/gpt-5","elo":1820},
 {"source":"design-arena","arena":"models","category":"uicomponent","model_permaslug":"anthropic/claude-opus-4-5","elo":1520}
 ]}`))
	if err != nil || len(design.Results) != 1 {
		t.Fatal(design, err)
	}
	sw.Fetched = time.Now()
	aa.Fetched = time.Now()
	design.Fetched = time.Now()
	reg := modelRegistry{sources: map[string]benchmarkSnapshot{sweSource: sw, analysisSource: aa, designSource: design}}
	all := map[string]capacity{"b": {Model: "gpt-5", Remaining: 85, Available: true}, "c": {Model: "Opus 4.5", Remaining: 70, Available: true}}
	reg.profiles(all)
	d, _ := demoTeam()
	for skill, want := range map[string]string{"debugging": "c", "coding": "c", "complex": "b", "writing": "b", "frontend": "b"} {
		r := teamRequest{Kind: "assign", To: "@auto", Skill: skill}
		if got, e := d.route(&r, d.Teams[0], all, false); e != nil || got != want {
			t.Fatal(skill, got, e)
		}
	}
	sw.Fetched = time.Now().Add(-8 * 24 * time.Hour)
	reg.sources[sweSource] = sw
	reg.profiles(all)
	if _, ok := all["c"].Scores["resolved"]; ok {
		t.Fatal("stale benchmark used")
	}
	for _, invalid := range []string{"{}", `{"data":[]}`, "broken"} {
		if _, err := parseBenchmarks(analysisSource, []byte(invalid)); err == nil {
			t.Fatal("accepted unusable source")
		}
	}
}

type benchmarkTransport func(*http.Request) (*http.Response, error)

func (f benchmarkTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBenchmarkRequestPrivacy(t *testing.T) {
	for src, url := range benchmarkURLs {
		client := &http.Client{Transport: benchmarkTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.String() != url || r.Body != nil {
				t.Fatal("unexpected outbound request")
			}
			auth := r.Header.Get("Authorization")
			if (src == sweSource && auth != "") || (src != sweSource && auth != "Bearer test-key") {
				t.Fatal("key sent to wrong source")
			}
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("test-key"))}, nil
		})}
		_, err := fetchBenchmark(context.Background(), client, src, "test-key")
		if err == nil || strings.Contains(err.Error(), "test-key") {
			t.Fatal(err)
		}
	}
}
func TestPreferencesSavedPrivately(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	s := newTestServer(t)
	s.models.dir = t.TempDir()
	body := `{"action":"save","settings":{"revision":0,"preferred":{"coding":"new-model-1"}}}`
	for _, code := range []int{204, 409} {
		r := httptest.NewRequest("POST", "/api/teams/models", strings.NewReader(body))
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		if rec.Code != code {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	raw, err := os.ReadFile(filepath.Join(s.models.dir, "model-preferences.json"))
	var prefs modelPreferences
	if err != nil || json.Unmarshal(raw, &prefs) != nil || prefs.Preferred["coding"] != "new-model-1" {
		t.Fatal(string(raw), err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/teams/models", nil))
	if strings.Contains(string(raw)+rec.Body.String(), "test-key") || !strings.Contains(rec.Body.String(), `"configured":true`) {
		t.Fatal("credential handling")
	}
}

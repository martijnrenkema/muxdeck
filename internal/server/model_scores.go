package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Only public benchmark data is requested. The caller supplies neither a
// URL nor a model, session or task name to these endpoints.
const (
	sweSource       = "SWE-bench Verified"
	analysisSource  = "Artificial Analysis"
	designSource    = "Design Arena"
	maxBenchmarkAge = 7 * 24 * time.Hour
)

var benchmarkURLs = map[string]string{
	sweSource:      "https://raw.githubusercontent.com/SWE-bench/swe-bench.github.io/master/data/leaderboards.json",
	analysisSource: "https://openrouter.ai/api/v1/benchmarks?source=artificial-analysis",
	designSource:   "https://openrouter.ai/api/v1/benchmarks?source=design-arena&arena=models&category=uicomponent",
}

type modelResult struct {
	Model  string  `json:"model"`
	Metric string  `json:"metric"`
	Value  float64 `json:"value"`
	Date   string  `json:"date,omitempty"`
}
type benchmarkSnapshot struct {
	Fetched  time.Time     `json:"fetched,omitzero"`
	AsOf     string        `json:"as_of,omitempty"`
	Citation string        `json:"citation,omitempty"`
	Error    string        `json:"error,omitempty"`
	Results  []modelResult `json:"results,omitempty"`
}

var versionedClaude = regexp.MustCompile(`^(?:claude-)?(opus|sonnet|haiku|fable)-(\d+)-(\d+)$`)
var reversedClaude = regexp.MustCompile(`^claude-(\d+)-(\d+)-(opus|sonnet|haiku|fable)$`)
var astraName = regexp.MustCompile(`^astra-(\d+)-(\d+)$`)
var modelChars = regexp.MustCompile(`^[a-z0-9][a-z0-9_./:+ -]{0,119}$`)

// Never fuzzy-match a model family or discard a version suffix.
var modelSeparator = strings.NewReplacer(".", "-", " ", "-", "_", "-")

func modelID(label string) string {
	id := strings.ToLower(strings.TrimSpace(label))
	if !modelChars.MatchString(id) {
		return ""
	}
	id = modelSeparator.Replace(id)
	for _, vendor := range []string{"anthropic/", "openai/", "google/"} {
		id = strings.TrimPrefix(id, vendor)
	}
	id = reversedClaude.ReplaceAllString(id, "claude-$3-$1-$2")
	id = versionedClaude.ReplaceAllString(id, "claude-$1-$2-$3")
	return astraName.ReplaceAllString(id, "gpt-$1-$2-astra")
}

func parseBenchmarks(source string, raw []byte) (benchmarkSnapshot, error) {
	var snap benchmarkSnapshot
	var err error
	if source == sweSource {
		var doc struct {
			Leaderboards []struct {
				Name    string
				Results []struct {
					Agent    string
					Model    string `json:"model_display"`
					Date     string
					Resolved *float64
				}
			}
		}
		err = json.Unmarshal(raw, &doc)
		snap.Citation = "SWE-bench Verified · mini-SWE-agent · swebench.com"
		for _, board := range doc.Leaderboards {
			if board.Name != "Verified" {
				continue
			}
			for _, r := range board.Results {
				if r.Agent != "mini-SWE-agent" || r.Resolved == nil || *r.Resolved < 0 || *r.Resolved > 100 || modelID(r.Model) == "" {
					continue
				}
				if _, e := time.Parse("2006-01-02", r.Date); e != nil {
					continue
				}
				snap.Results = append(snap.Results, modelResult{r.Model, "resolved", *r.Resolved, r.Date})
			}
		}
	} else {
		var doc struct {
			Data []struct {
				Source       string
				Model        string   `json:"model_permaslug"`
				Intelligence *float64 `json:"intelligence_index"`
				Multilingual *float64 `json:"multilingual_index"`
				Category     string
				Arena        string
				Elo          *float64
			}
			Meta struct {
				AsOf     string `json:"as_of"`
				Citation string
			}
		}
		err = json.Unmarshal(raw, &doc)
		snap.AsOf = doc.Meta.AsOf
		snap.Citation = doc.Meta.Citation
		for _, r := range doc.Data {
			if modelID(r.Model) == "" {
				continue
			}
			add := func(metric string, n *float64, limit float64) {
				if n != nil && *n >= 0 && *n <= limit {
					snap.Results = append(snap.Results, modelResult{r.Model, metric, *n, ""})
				}
			}
			switch {
			case source == analysisSource && r.Source == "artificial-analysis":
				add("intelligence", r.Intelligence, 100)
				add("multilingual", r.Multilingual, 100)
			case source == designSource && r.Source == "design-arena" && r.Category == "uicomponent" && r.Arena == "models":
				add("ui_elo", r.Elo, 5000)
			}
		}
	}
	if err != nil || len(snap.Results) == 0 {
		return benchmarkSnapshot{}, errors.New("no usable scores in source response")
	}
	return snap, nil
}

func needsKey(source string) bool { return source == analysisSource || source == designSource }

func fetchBenchmark(ctx context.Context, client *http.Client, source, key string) (benchmarkSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, benchmarkURLs[source], nil)
	if err != nil {
		return benchmarkSnapshot{}, err
	}
	if needsKey(source) {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return benchmarkSnapshot{}, errors.New("could not reach benchmark source")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return benchmarkSnapshot{}, fmt.Errorf("benchmark source returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return benchmarkSnapshot{}, errors.New("could not read benchmark data")
	}
	return parseBenchmarks(source, raw)
}

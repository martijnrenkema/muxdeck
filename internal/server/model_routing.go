package server

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Keep the heuristics small. A lead can supply the skill and difficulty
// explicitly; no task text leaves the daemon for classification.
var skillHints = []struct {
	skill string
	re    *regexp.Regexp
}{
	{"writing", regexp.MustCompile(`(?i)\b(webtekst(en)?|websitetekst(en)?|tekst(en)?|copywriting|webcopy|marketing copy|schrijfstijl|herschrijf|rewrite|translation|vertaling|blogpost|seo|prose|writing)\b`)},
	{"frontend", regexp.MustCompile(`(?i)\b(front[ -]?end|css|html|react|vue|svelte|ui|ux|design|homepage|website|landing ?page|landingspagina|webdesign|tailwind|layout|vormgeving)\b`)},
	{"debugging", regexp.MustCompile(`(?i)\b(debug\w*|bug\w*|crash\w*|regression|regressie|storing|foutmelding|deadlock)\b`)},
}
var difficultTask = regexp.MustCompile(`(?i)\b(complex|complexe|hardest|extreme|extreem|moeilijk|moeilijke|deadlock|race condition|raceconditie|extremely difficult)\b`)

func supportedSkill(skill string) bool {
	switch skill {
	case "coding", "debugging", "complex", "writing", "frontend":
		return true
	}
	return false
}
func (r teamRequest) taskSkill() (string, error) {
	skill := r.Skill
	if skill == "" || skill == "auto" {
		skill = "coding"
		for _, hint := range skillHints {
			if hint.re.MatchString(r.Text) {
				skill = hint.skill
				break
			}
		}
	}
	if !supportedSkill(skill) {
		return "", fmt.Errorf("unknown skill %q", skill)
	}
	switch r.Difficulty {
	case "", "auto", "normal", "hard", "extreme":
	default:
		return "", fmt.Errorf("unknown difficulty %q", r.Difficulty)
	}
	hard := r.Difficulty == "hard" || r.Difficulty == "extreme" ||
		(r.Difficulty != "normal" && difficultTask.MatchString(r.Text))
	if hard && (skill == "coding" || skill == "debugging") {
		skill = "complex"
	}
	return skill, nil
}

type modelProfile struct {
	Preferred map[string]bool    `json:"preferred,omitempty"`
	Scores    map[string]float64 `json:"scores,omitempty"`
}

func (b *modelRegistry) profiles(all map[string]capacity) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for ref, c := range all {
		id := modelID(c.Model)
		if id == "" {
			continue
		}
		c.Preferred = map[string]bool{}
		c.Scores = map[string]float64{}
		for skill, label := range b.prefs.Preferred {
			if modelID(label) == id {
				c.Preferred[skill] = true
			}
		}
		for _, snap := range b.sources {
			if snap.Fetched.After(now) || now.Sub(snap.Fetched) > maxBenchmarkAge {
				continue
			}
			for _, r := range snap.Results {
				if modelID(r.Model) != id {
					continue
				}
				// For repeated runs of a version show its best result.
				if v, ok := c.Scores[r.Metric]; !ok || r.Value > v {
					c.Scores[r.Metric] = r.Value
				}
			}
		}
		all[ref] = c
	}
}

type candidate struct {
	ref  string
	room int
	c    capacity
}

// Compare within one leaderboard. Missing results are unknown, never zero.
// Fall back to shared quota when there is no comparable measurement.
func chooseModel(skill string, candidates []candidate) (string, string) {
	preferred := false
	for _, p := range candidates {
		if p.c.Preferred[skill] {
			preferred = true
		}
	}
	metric := map[string]string{"coding": "resolved", "debugging": "resolved", "complex": "intelligence", "writing": "multilingual", "frontend": "ui_elo"}[skill]
	if preferred || len(candidates) < 2 {
		metric = ""
	}
	for _, p := range candidates {
		if _, ok := p.c.Scores[metric]; !ok {
			metric = ""
			break
		}
	}
	var winner candidate
	for _, p := range candidates {
		if preferred && !p.c.Preferred[skill] {
			continue
		}
		if winner.ref == "" || p.c.Scores[metric] > winner.c.Scores[metric] ||
			(p.c.Scores[metric] == winner.c.Scores[metric] && p.room > winner.room) {
			winner = p
		}
	}
	why := "available quota and workload"
	if preferred {
		why = "preferred model"
	} else if metric != "" {
		label := map[string]string{"resolved": "SWE-bench Verified %", "intelligence": "Artificial Analysis intelligence", "multilingual": "Artificial Analysis multilingual", "ui_elo": "Design Arena UI Elo"}[metric]
		why = fmt.Sprintf("%s %g", label, winner.c.Scores[metric])
	}
	name := strings.TrimSpace(winner.c.Model)
	if name == "" {
		name = "unknown model"
	}
	return winner.ref, fmt.Sprintf("%s · %s · %s · %d%% left", skill, name, why, winner.c.Remaining)
}

package server

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/agent"
	"github.com/josecarlosrivas/muxdeck/internal/tmux"
)

type allowance struct {
	Left     int   `json:"left"`
	Reset    int64 `json:"reset"`
	Observed int64 `json:"observed"`
}
type capacity struct {
	modelProfile
	Model     string               `json:"model,omitempty"`
	Agent     string               `json:"agent"`
	Windows   map[string]allowance `json:"windows"`
	Available bool                 `json:"available"`
	Remaining int                  `json:"remaining"` // -1 when either window is unknown
}

var limitValue = regexp.MustCompile(`^(5h|7d) ([0-9]{1,3})%`)

// A watcher's heartbeat must not refresh the original measurement. Like
// the sidebar, assume one shared account per provider on this machine.
func (s *Server) capacities(ss []tmux.Session) map[string]capacity {
	out := map[string]capacity{}
	accounts := map[string]map[string]allowance{}
	now := time.Now().Unix()
	for _, x := range ss {
		st, ok := s.agents.Get(x.Name)
		if !ok {
			continue
		}
		windows := accounts[st.Agent]
		if windows == nil {
			windows = map[string]allowance{}
			accounts[st.Agent] = windows
		}
		for _, c := range st.Chips {
			if c.Key != "5-hour limit" && c.Key != "7-day limit" {
				continue
			}
			f := limitValue.FindStringSubmatch(c.Value)
			if f == nil || c.ResetsAt <= now || c.ObservedAt > now+60 || c.ObservedAt < now-1800 {
				continue
			}
			used, _ := strconv.Atoi(f[2])
			if used > 100 {
				continue
			}
			a := allowance{100 - used, c.ResetsAt, c.ObservedAt}
			prev := windows[f[1]]
			if a.Observed > prev.Observed || a.Observed == prev.Observed && a.Left < prev.Left {
				windows[f[1]] = a
			}
		}
		ready := st.State == agent.StateWaiting && strings.Contains(st.Note, " is done ") && len(s.perms.forSession(x.Name)) == 0 && len(s.blocks.forSession(x.Name)) == 0
		out[x.Ref] = capacity{Agent: st.Agent, Model: st.Model, Windows: windows, Available: ready, Remaining: -1}
	}
	for k, c := range out {
		if len(c.Windows) == 2 {
			c.Remaining = min(c.Windows["5h"].Left, c.Windows["7d"].Left)
			out[k] = c
		}
	}
	s.models.profiles(out)
	return out
}

func (d teamData) route(r *teamRequest, t team, all map[string]capacity, owner bool) (string, error) {
	if r.To != "@auto" {
		if !owner {
			for _, w := range all[r.To].Windows {
				if w.Left <= t.Reserve {
					return "", fmt.Errorf("at or below %d%% reserve, use @auto or ask the owner", t.Reserve)
				}
			}
		}
		return r.To, nil
	}
	// Shared quotas are not additive. Spread concurrent assignments over
	// providers by dividing spare capacity by the projected active load.
	load := map[string]int{}
	for _, a := range d.Tasks {
		if a.open() {
			if c, ok := all[a.Owner]; ok {
				load[c.Agent]++
			}
		}
	}
	skill, err := r.taskSkill()
	if err != nil {
		return "", err
	}
	var choices []candidate
	for _, m := range t.Members {
		if m.Role != "developer" && (r.Kind != "review" || m.Role != "reviewer") {
			continue
		}
		c, ok := all[m.Ref]
		if !ok || !c.Available || c.Remaining <= t.Reserve || d.active(m.Ref) != nil || d.head(m.Ref) != nil {
			continue
		}
		// Prefer the account with the most headroom. Break ties in favor
		// of a dedicated reviewer, then by roster order.
		n := 2 * (100 * (c.Remaining - t.Reserve) / (1 + load[c.Agent]))
		if m.Role == "reviewer" {
			n++
		}
		choices = append(choices, candidate{m.Ref, n, c})
	}
	if len(choices) == 0 {
		return "", errors.New("no free member with both limits fresh and above reserve. Check team capacity or choose explicitly")
	}
	best, why := chooseModel(skill, choices)
	r.routing = why
	return best, nil
}

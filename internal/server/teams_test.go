package server

import (
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/agent"
	"github.com/josecarlosrivas/muxdeck/internal/tmux"
)

func demoTeam() (teamData, []tmux.Session) {
	t := team{ID: "test", Name: "Demo", Revision: 1, Reserve: 15, Mode: "team", Members: []member{{"a", "lead", "lead"}, {"b", "api", "developer"}, {"c", "web", "developer"}, {"d", "qa", "reviewer"}}}
	var ss []tmux.Session
	for _, m := range t.Members {
		ss = append(ss, tmux.Session{Ref: m.Ref, Name: m.Name})
	}
	return teamData{Teams: []team{t}}, ss
}
func TestTeamLifecycle(t *testing.T) {
	d, ss := demoTeam()
	req := teamRequest{Kind: "assign", To: "b", Text: "test it"}
	for _, actor := range []string{"b", "c", "x"} {
		if d.apply(req, actor, ss) == nil {
			t.Fatal("non-lead assigned")
		}
	}
	d.Teams[0].Mode = "manual"
	if d.apply(req, "a", ss) == nil {
		t.Fatal("manual mode ignored")
	}
	req.Team = d.Teams[0]
	if err := d.apply(req, "", ss); err != nil {
		t.Fatal(err)
	}
	d.Teams[0].Mode = "team"
	if d.apply(req, "a", ss) == nil {
		t.Fatal("two open tasks")
	}
	a := d.Tasks[0]
	d.Messages[0].State = "sent"
	ack := teamRequest{Kind: "ack", ID: d.Messages[0].ID}
	if d.apply(ack, "c", ss) == nil || d.apply(ack, "b", ss) != nil || d.Messages[0].State != "acknowledged" {
		t.Fatal("bad receipt")
	}
	report := teamRequest{Kind: "progress", ID: a.ID, Text: "halfway"}
	if d.apply(report, "c", ss) == nil || d.apply(report, "b", ss) != nil || d.Messages[1].State != "recorded" {
		t.Fatal("bad progress")
	}
	if d.head("a") != nil {
		t.Fatal("progress woke the lead")
	}
	ss[0].Name = "renamed"
	ss = append(ss, tmux.Session{Name: "lead", Ref: "new"})
	report.Kind = "done"
	if err := d.apply(report, "b", ss); err != nil {
		t.Fatal(err)
	}
	if d.head("a").To != "renamed" || d.head("new") != nil || d.active("b") != nil {
		t.Fatal("report not routed by ref")
	}
	if d.apply(report, "b", ss) == nil {
		t.Fatal("stale report accepted")
	}
}
func TestTeamRoster(t *testing.T) {
	d, ss := demoTeam()
	req := teamRequest{Kind: "save", Team: team{Name: "T", Mode: "team", Members: []member{{Ref: "b", Role: "lead"}}}}
	if d.apply(req, "", ss) == nil {
		t.Fatal("duplicate membership")
	}
	old := d.Teams[0]
	req.Team = old
	req.Team.Members = append([]member(nil), old.Members...)
	req.Team.Members[1].Role = "lead"
	if d.apply(req, "", ss) == nil {
		t.Fatal("two leads")
	}
	req.Team.Members[0].Role = "developer"
	if d.apply(req, "a", ss) == nil {
		t.Fatal("agent could edit team")
	}
	if err := d.apply(req, "", ss); err != nil {
		t.Fatal(err)
	}
	if d.Teams[0].lead().Ref != "b" || d.apply(req, "", ss) == nil {
		t.Fatal("bad revision")
	}
	if d.apply(teamRequest{Kind: "assign", To: "c", Text: "old authority"}, "a", ss) == nil {
		t.Fatal("old lead retained authority")
	}
}
func TestTeamQueueRestart(t *testing.T) {
	d, ss := demoTeam()
	if err := d.apply(teamRequest{Kind: "assign", To: "b", Text: "first"}, "a", ss); err != nil {
		t.Fatal(err)
	}
	_ = d.add(letter{To: "api", Target: "b", Text: "second"})
	if d.head("b").Text != "first" {
		t.Fatal("order")
	}
	path := filepath.Join(t.TempDir(), "teams.json")
	b := teamBoard{path: path}
	if err := b.commit(d); err != nil {
		t.Fatal(err)
	}
	restored := teamBoard{path: path}
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	first := restored.data.head("b")
	if first == nil || first.Text != "first" || restored.data.active("b").Text != "first" {
		t.Fatal("lost queue or task")
	}
	first.State = "sending"
	if err := restored.commit(restored.data); err != nil {
		t.Fatal(err)
	}
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	if restored.data.Messages[0].State != "uncertain" || restored.data.head("b").Text != "second" {
		t.Fatal("replayed ambiguous send")
	}
	if err := restored.data.apply(teamRequest{Kind: "cancel", ID: restored.data.head("b").ID}, "", ss); err != nil || restored.data.head("b") != nil {
		t.Fatal("cancel failed")
	}
}
func TestTeamCapacity(t *testing.T) {
	d, ss := demoTeam()
	s := &Server{agents: agent.NewStore()}
	now := time.Now().Unix()
	set := func(name, provider string, h, w int, observed, reset int64) {
		s.agents.Set(name, agent.Status{Agent: provider, State: "waiting", Note: "agent is done waiting", Chips: []agent.Chip{
			{Key: "5-hour limit", Value: fmt.Sprintf("5h %d%%", h), ResetsAt: reset, ObservedAt: observed},
			{Key: "7-day limit", Value: fmt.Sprintf("7d %d%%", w), ResetsAt: reset, ObservedAt: observed},
		}})
	}
	set("lead", "codex", 1, 1, now-30, now+600)
	set("api", "codex", 10, 95, now, now+600)
	set("web", "claude-code", 20, 30, now, now+600)
	c := s.capacities(ss)
	if c["a"].Remaining != 5 || c["b"].Remaining != 5 || c["c"].Remaining != 70 {
		t.Fatal(c)
	}
	r := teamRequest{Kind: "assign", To: "@auto"}
	roster := d.Teams[0]
	if v, e := d.route(&r, roster, c, false); e != nil || v != "c" {
		t.Fatal(v, e)
	}
	r.To = "b"
	if _, e := d.route(&r, roster, c, false); e == nil {
		t.Fatal("lead ignored reserve")
	}
	if _, e := d.route(&r, roster, c, true); e != nil {
		t.Fatal(e)
	}
	r.To = "@auto"
	set("web", "claude-code", 1, 1, now-2000, now+600)
	if _, e := d.route(&r, roster, s.capacities(ss), false); e == nil {
		t.Fatal("stale data selected")
	}
	set("web", "claude-code", 1, 1, now, now-1)
	if _, e := d.route(&r, roster, s.capacities(ss), false); e == nil {
		t.Fatal("expired data selected")
	}
	set("qa", "claude-code", 5, 15, now, now+600)
	r.Kind = "review"
	if v, e := d.route(&r, roster, s.capacities(ss), false); e != nil || v != "d" {
		t.Fatal(v, e)
	}
}
func TestInboxRefusal(t *testing.T) {
	for _, reply := range []string{"rejected", `{"ok":false}`, `{"error":"refused"}`, "unexpected"} {
		sock := filepath.Join(t.TempDir(), "in.sock")
		l, e := net.Listen("unix", sock)
		if e != nil {
			t.Fatal(e)
		}
		go func() {
			c, e := l.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			_, _ = io.ReadAll(c)
			_, _ = io.WriteString(c, reply)
		}()
		err := deliverInbox(sock, "hello")
		l.Close()
		if err == nil {
			t.Fatal("accepted", reply)
		}
	}
}
func TestTeamControlRejectsCLI(t *testing.T) {
	s := newTestServer(t)
	r := httptest.NewRequest("POST", "/api/teams", strings.NewReader(`{"kind":"save"}`))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	if rec.Code != 403 {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestTeamSharedLoad(t *testing.T) {
	d, ss := demoTeam()
	r := teamRequest{Kind: "assign", To: "@auto"}
	roster := d.Teams[0]
	c := map[string]capacity{
		"b":     {Agent: "codex", Available: true, Remaining: 80},
		"c":     {Agent: "claude-code", Available: true, Remaining: 65},
		"other": {Agent: "codex", Remaining: 80},
	}
	if v, e := d.route(&r, roster, c, false); e != nil || v != "b" {
		t.Fatal(v, e)
	}
	d.Tasks = append(d.Tasks, assignment{ID: "prior", Team: "another", Owner: "other", State: "working"})
	if v, e := d.route(&r, roster, c, false); e != nil || v != "c" {
		t.Fatal(v, e)
	}
	// A cancelled message cannot be reclaimed while a worker is preparing it.
	if err := d.apply(teamRequest{Kind: "assign", To: "c", Text: "test"}, "a", ss); err != nil {
		t.Fatal(err)
	}
	m := d.Messages[0]
	if err := d.apply(teamRequest{Kind: "cancel", ID: m.ID}, "", ss); err != nil {
		t.Fatal(err)
	}
	b := teamBoard{data: d}
	if b.claim(m) || d.active("c") != nil {
		t.Fatal("cancelled work reclaimed")
	}
}
func TestTeamExclusiveStore(t *testing.T) {
	b := teamBoard{path: filepath.Join(t.TempDir(), "teams.json")}
	if err := b.open(); err != nil {
		t.Fatal(err)
	}
	defer b.lock.Close()
	other := teamBoard{path: b.path}
	if other.open() == nil {
		other.lock.Close()
		t.Fatal("opened two workers on one queue")
	}
}
func TestTeamPendingSurvivesHistoryLimit(t *testing.T) {
	var d teamData
	_ = d.add(letter{Text: "first", Target: "a"})
	for i := 0; i < 320; i++ {
		_ = d.add(letter{Text: "sent", State: "sent", Target: "a"})
	}
	b := teamBoard{}
	if err := b.commit(d); err != nil {
		t.Fatal(err)
	}
	if len(b.data.Messages) != 301 || b.data.head("a").Text != "first" {
		t.Fatal("lost waiting message")
	}
}

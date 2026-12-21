package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/push"
	"github.com/josecarlosrivas/muxdeck/internal/tmux"
)

// Members and recipients are pinned to session references. Names are display
// labels only. The UI edits the roster, agents can only act within it.
type member struct {
	Ref  string `json:"ref"`
	Name string `json:"name"`
	Role string `json:"role"`
}
type team struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Mode     string   `json:"mode"`
	Reserve  int      `json:"reserve"`
	Revision int      `json:"revision"`
	Members  []member `json:"members"`
}

func (t team) find(ref string) member {
	for _, m := range t.Members {
		if m.Ref == ref {
			return m
		}
	}
	return member{}
}
func (t team) lead() member {
	for _, m := range t.Members {
		if m.Role == "lead" {
			return m
		}
	}
	return member{}
}

type assignment struct {
	ID     string `json:"id"`
	Team   string `json:"team"`
	Owner  string `json:"owner"`
	Text   string `json:"text"`
	State  string `json:"state"`
	Report string `json:"report,omitempty"`
}

func (a assignment) open() bool {
	return a.State != "done" && a.State != "cancelled" && a.State != "failed"
}

type letter struct {
	Routing string    `json:"routing,omitempty"`
	ID      string    `json:"id"`
	Team    string    `json:"team,omitempty"`
	Task    string    `json:"task,omitempty"`
	Kind    string    `json:"kind"`
	From    string    `json:"from"`
	Sender  string    `json:"sender,omitempty"`
	To      string    `json:"to"`
	Target  string    `json:"target"`
	Text    string    `json:"text"`
	Added   time.Time `json:"added"`
	State   string    `json:"state"`
	Reason  string    `json:"reason,omitempty"`
	Via     string    `json:"via,omitempty"`
}

func (m letter) pending() bool { return m.State == "queued" || m.State == "sending" }

type teamData struct {
	Teams    []team       `json:"teams"`
	Tasks    []assignment `json:"tasks"`
	Messages []letter     `json:"messages"`
}

func (d teamData) byID(id string) team {
	for _, t := range d.Teams {
		if t.ID == id {
			return t
		}
	}
	return team{}
}
func (d teamData) forRef(ref string) team {
	for _, t := range d.Teams {
		if t.find(ref).Ref != "" {
			return t
		}
	}
	return team{}
}
func (d teamData) active(ref string) *assignment {
	for i := range d.Tasks {
		a := &d.Tasks[i]
		if a.Owner == ref && a.open() {
			return a
		}
	}
	return nil
}
func (d teamData) copy() teamData {
	// Roster changes replace the whole team. Member slices are immutable.
	return teamData{slices.Clone(d.Teams), slices.Clone(d.Tasks), slices.Clone(d.Messages)}
}

type teamBoard struct {
	mu          sync.Mutex
	data        teamData
	path        string
	unavailable error
	running     map[string]bool
	lock        *os.File
}

func (s *Server) StartTeams(dir string) {
	b := &s.board
	b.path = filepath.Join(dir, "teams.json")
	if err := b.open(); err != nil {
		b.unavailable = errors.New("team store unavailable, check daemon log")
		log.Printf("teams: %v", err)
		return
	}
	s.startModels(dir)
	s.startTeamSocket(filepath.Join(dir, "teams.sock"))
	b.mu.Lock()
	s.startWorkersLocked()
	b.mu.Unlock()
}

// Do not replay pending work twice when a second daemon starts.
func (b *teamBoard) open() error {
	if err := os.MkdirAll(filepath.Dir(b.path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(b.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return err
	}
	b.lock = f
	return b.load()
}
func (b *teamBoard) load() error {
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var d teamData
	if err = json.Unmarshal(raw, &d); err != nil {
		return err
	}
	for i, m := range d.Messages {
		// A crash between paste/write and committing the result is ambiguous.
		// Never automatically replay such a prompt.
		if m.State == "sending" {
			d.Messages[i].State = "uncertain"
			d.Messages[i].Reason = "daemon restarted during delivery"
		}
	}
	return b.commit(d)
}

// Caller holds mu. Never publish or acknowledge a change before fsync.
func (b *teamBoard) commit(d teamData) error {
	if b.unavailable != nil {
		return b.unavailable
	}
	if n := len(d.Messages) - 300; n > 0 {
		d.Messages = append(slices.DeleteFunc(d.Messages[:n:n], func(m letter) bool { return !m.pending() }), d.Messages[n:]...)
	}
	if n := len(d.Tasks) - 100; n > 0 {
		d.Tasks = append(slices.DeleteFunc(d.Tasks[:n:n], func(a assignment) bool { return !a.open() }), d.Tasks[n:]...)
	}
	if b.path != "" {
		raw, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if err = push.WriteFileSync(b.path, raw); err != nil {
			return err
		}
	}
	b.data = d
	return nil
}

type teamBadge struct {
	Name string      `json:"name"`
	Role string      `json:"role"`
	Lead string      `json:"lead"`
	Task *assignment `json:"task,omitempty"`
}

func currentName(ss []tmux.Session, ref string) string {
	for _, x := range ss {
		if x.Ref == ref {
			return x.Name
		}
	}
	return ""
}
func sessionRef(ss []tmux.Session, name string) string {
	for _, x := range ss {
		if x.Name == name {
			return x.Ref
		}
	}
	return ""
}
func (b *teamBoard) badges(ss []tmux.Session) map[string]*teamBadge {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]*teamBadge{}
	for _, t := range b.data.Teams {
		for _, m := range t.Members {
			out[m.Ref] = &teamBadge{t.Name, m.Role, currentName(ss, t.lead().Ref), b.data.active(m.Ref)}
		}
	}
	return out
}

func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	b := &s.board
	b.mu.Lock()
	d, loadErr := b.data, b.unavailable
	b.mu.Unlock()
	if loadErr != nil {
		writeErr(w, loadErr)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ss, err := tmux.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, struct {
		teamData
		Capacity map[string]capacity `json:"capacity"`
	}{d, s.capacities(ss)})
}

type teamRequest struct {
	Skill      string `json:"skill"`
	Difficulty string `json:"difficulty"`
	routing    string
	Kind       string `json:"kind"`
	Team       team   `json:"team"`
	To         string `json:"to"`
	From       string `json:"from"`
	ID         string `json:"id"`
	Text       string `json:"text"`
}

func (s *Server) handleTeamControl(w http.ResponseWriter, r *http.Request) {
	// Only the dashboard edits teams. Like terminal access this is an owner
	// operation within muxdeck's existing authentication boundary.
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" && r.Header.Get("Origin") == "" {
		writeJSON(w, 403, map[string]string{"error": "use the muxdeck dashboard to manage teams"})
		return
	}
	s.teamAction(w, r, true, 0)
}

func (s *Server) teamAction(w http.ResponseWriter, r *http.Request, owner bool, pid int) {
	var req teamRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	ss, err := tmux.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	actor := ""
	if !owner {
		name := s.peerSession(pid, ss)
		actor = sessionRef(ss, name)
		if actor == "" || (req.From != "" && name != req.From) {
			writeJSON(w, 403, map[string]string{"error": "cannot match sender to a live agent session. Check muxdeck-msg team and --from"})
			return
		}
		if req.To != "" && req.To != "@lead" && req.To != "@auto" {
			if strings.HasPrefix(req.To, "@") && req.Kind == "message" {
				req.To = strings.TrimPrefix(req.To, "@")
			} else {
				req.To = sessionRef(ss, req.To)
			}
		}
	}
	b := &s.board
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.data.copy()
	start := len(d.Messages)
	if req.Kind == "assign" || req.Kind == "review" {
		t := d.byID(req.Team.ID)
		if !owner {
			t = d.forRef(actor)
		}
		if t.ID != "" {
			req.To, err = d.route(&req, t, s.capacities(ss), owner)
		}
	}
	if err == nil {
		err = d.apply(req, actor, ss)
	}
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	created := slices.Clone(d.Messages[start:])
	if err = b.commit(d); err != nil {
		writeErr(w, err)
		return
	}
	s.startWorkersLocked()
	s.changes.bump()
	out := map[string]any{"ok": true, "messages": created}
	if req.Kind == "save" {
		out["team_id"] = d.Teams[len(d.Teams)-1].ID
	}
	writeJSON(w, 200, out)
}

func (d *teamData) edit(req teamRequest, ss []tmux.Session) error {
	t := req.Team
	old := d.byID(t.ID)
	if t.ID != "" && (old.ID == "" || old.Revision != t.Revision) {
		return errors.New("team changed, reopen it before saving")
	}
	if req.Kind == "delete" {
		if old.ID == "" {
			return errors.New("unknown team")
		}
		t.Members = nil
	} else {
		t.Name = strings.TrimSpace(cleanPrompt(t.Name))
		if t.Reserve < 0 || t.Reserve > 90 || t.Name == "" || len([]rune(t.Name)) > 60 || strings.ContainsAny(t.Name, "\n\t") || len(t.Members) > 32 || (t.Mode != "manual" && t.Mode != "team") {
			return errors.New("invalid team name, mode or size")
		}
		seen := map[string]bool{}
		leads := 0
		for i, m := range t.Members {
			if m.Ref == "" || seen[m.Ref] {
				return errors.New("choose each session once")
			}
			seen[m.Ref] = true
			if other := d.forRef(m.Ref); other.ID != "" && other.ID != t.ID {
				return errors.New("a session is already on another team")
			}
			name := currentName(ss, m.Ref)
			if name == "" {
				name = old.find(m.Ref).Name
			}
			if !tmux.ValidName(name) {
				return errors.New("session missing or invalid")
			}
			t.Members[i].Name = name
			switch m.Role {
			case "lead":
				leads++
			case "developer", "reviewer", "advisor":
			default:
				return errors.New("invalid team role")
			}
		}
		if leads != 1 {
			return errors.New("choose exactly one lead")
		}
	}
	if old.ID != "" {
		for _, m := range d.Messages {
			if m.Team == old.ID && m.pending() {
				return errors.New("wait for pending messages or cancel them first")
			}
		}
		for _, m := range old.Members {
			if t.find(m.Ref).Role != m.Role && d.active(m.Ref) != nil {
				return errors.New("finish or cancel the member's open task before changing their role")
			}
		}
		d.Teams = slices.DeleteFunc(d.Teams, func(x team) bool { return x.ID == old.ID })
	} else {
		t.ID = newID()
	}
	if req.Kind != "delete" {
		t.Revision = old.Revision + 1
		d.Teams = append(d.Teams, t)
	}
	return nil
}

func (d *teamData) add(m letter) error {
	n := 0
	for _, x := range d.Messages {
		if x.pending() {
			n++
		}
	}
	if n >= 256 {
		return errors.New("message queue full")
	}
	m.ID = newID()
	m.Added = time.Now()
	if m.State == "" {
		m.State = "queued"
	}
	d.Messages = append(d.Messages, m)
	return nil
}

// An empty actor is reserved for the dashboard. No team action can approve
// a terminal permission request.
func (d *teamData) apply(r teamRequest, actor string, ss []tmux.Session) error {
	owner := actor == ""
	t := d.forRef(actor)
	if owner {
		switch r.Kind {
		case "save", "delete":
			return d.edit(r, ss)
		case "cancel":
			for i, m := range d.Messages {
				if m.ID == r.ID && m.State == "queued" {
					d.Messages[i].State = "cancelled"
					if m.Kind == "assign" || m.Kind == "review" {
						d.cancel(m.Task)
					}
					return nil
				}
			}
			if d.cancel(r.ID) {
				return nil
			}
			return errors.New("already sent, closed or sending")
		}
		t = d.byID(r.Team.ID)
		if t.ID == "" || t.Revision != r.Team.Revision {
			return errors.New("team changed, reopen it")
		}
	}
	if !owner && (r.Kind == "ack" || r.Kind == "reply") {
		r.To = ""
		for i, m := range d.Messages {
			if m.ID != r.ID || m.Target != actor {
				continue
			}
			if m.State != "sent" && m.State != "uncertain" && m.State != "acknowledged" {
				return errors.New("message is not awaiting acknowledgement")
			}
			d.Messages[i].State = "acknowledged"
			d.Messages[i].Reason = ""
			if r.Kind == "ack" {
				return nil
			}
			if m.Sender == "" {
				return errors.New("this message has no reply address")
			}
			r.To = m.Sender
			break
		}
		if r.To == "" || r.Kind == "ack" {
			return errors.New("message not found for this session")
		}
	}
	text := strings.TrimSpace(cleanPrompt(r.Text))
	if r.Kind != "brief" && (text == "" || len([]rune(text)) > 1500) {
		return errors.New("use 1–1500 characters")
	}
	from := currentName(ss, actor)
	if owner {
		from = "dashboard"
	}
	m := letter{From: from, Sender: actor, Text: text, Kind: r.Kind, Team: t.ID}
	send := func(target string) error {
		m.Target = target
		m.To = currentName(ss, target)
		if !tmux.ValidName(m.To) || target == actor {
			return errors.New("choose another live session")
		}
		return d.add(m)
	}
	if r.Kind == "reply" || r.Kind == "message" {
		if owner && t.find(r.To).Ref == "" {
			return errors.New("choose a member of this team")
		}
		if r.To == "@lead" {
			r.To = t.lead().Ref
		}
		if t.find(r.To).Ref == "" {
			m.Team = ""
		}
		return send(r.To)
	}
	if t.ID == "" {
		return errors.New("create or join a team in muxdeck first")
	}
	lead := t.lead().Ref
	directs := owner || (actor == lead && t.Mode == "team")
	switch r.Kind {
	case "brief", "broadcast":
		if !directs || (!owner && r.Kind == "brief") {
			return errors.New("only the dashboard or an enabled lead can broadcast")
		}
		if r.Kind == "brief" {
			m.Text = "Check your role with muxdeck-msg team. Wait for instructions from the owner or lead. No reply needed."
		}
		for _, p := range t.Members {
			if p.Ref != actor {
				if err := send(p.Ref); err != nil {
					return err
				}
			}
		}
		return nil
	case "assign", "review":
		if !directs {
			return errors.New("only the dashboard or the lead in team mode can assign tasks")
		}
		p := t.find(r.To)
		if p.Ref == "" || p.Role == "lead" {
			return errors.New("choose a member of this team")
		}
		if p.Role == "reviewer" && r.Kind != "review" {
			return errors.New("use review for a reviewer")
		}
		if d.active(p.Ref) != nil {
			return errors.New("member has an open task")
		}
		m.Task = newID()
		m.Routing = r.routing
		d.Tasks = append(d.Tasks, assignment{ID: m.Task, Team: t.ID, Owner: p.Ref, Text: text, State: "assigned"})
		return send(p.Ref)
	case "ask":
		if r.To == "@lead" {
			r.To = lead
		}
		if t.find(r.To).Ref == "" {
			return errors.New("choose a team member or @lead")
		}
		return send(r.To)
	case "progress", "blocked", "done":
		a := d.active(actor)
		if a == nil || a.ID != r.ID {
			return errors.New("specify your open task ID from muxdeck-msg team")
		}
		for i, msg := range d.Messages {
			if msg.Task != a.ID || (msg.Kind != "assign" && msg.Kind != "review") {
				continue
			}
			if msg.pending() {
				return errors.New("assignment is still pending")
			}
			if msg.State == "sent" || msg.State == "uncertain" {
				d.Messages[i].State = "acknowledged"
				d.Messages[i].Reason = ""
			}
		}
		a.Report = text
		a.State = r.Kind
		m.Task = a.ID
		if r.Kind == "progress" {
			a.State = "working"
			m.State = "recorded"
		}
		if t.Mode == "manual" || currentName(ss, lead) == "" {
			m.State = "recorded"
		}
		if m.State == "recorded" {
			m.To = "dashboard"
			return d.add(m)
		}
		return send(lead)
	default:
		return fmt.Errorf("unknown action %q", r.Kind)
	}
}

func (d *teamData) cancel(id string) bool {
	for i, a := range d.Tasks {
		if a.ID == id && a.open() {
			for _, m := range d.Messages {
				if m.Task == id && m.State == "sending" {
					return false
				}
			}
			d.Tasks[i].State = "cancelled"
			for j, m := range d.Messages {
				if m.Task == id && m.State == "queued" {
					d.Messages[j].State = "cancelled"
				}
			}
			return true
		}
	}
	return false
}

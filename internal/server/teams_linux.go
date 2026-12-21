package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/josecarlosrivas/muxdeck/internal/subagent"
	"github.com/josecarlosrivas/muxdeck/internal/tmux"
)

// This endpoint only accepts a local process. --from is a cross-check,
// never a way to acquire another session's role.
type peerKey struct{}

func (s *Server) startTeamSocket(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		c, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			c.Close()
			log.Printf("teams: socket already in use")
			return
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			_ = os.Remove(path)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		log.Printf("teams: %v", err)
		return
	}
	if err = os.Chmod(path, 0600); err != nil {
		l.Close()
		log.Printf("teams: %v", err)
		return
	}
	h := http.NewServeMux()
	h.HandleFunc("POST /action", s.auth(func(w http.ResponseWriter, r *http.Request) {
		pid, _ := r.Context().Value(peerKey{}).(int)
		s.teamAction(w, r, false, pid)
	}))
	srv := http.Server{Handler: h, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			raw, err := c.(*net.UnixConn).SyscallConn()
			if err != nil {
				return ctx
			}
			_ = raw.Control(func(fd uintptr) {
				cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
				if err == nil && int(cred.Uid) == os.Getuid() {
					ctx = context.WithValue(ctx, peerKey{}, int(cred.Pid))
				}
			})
			return ctx
		}}
	go func() {
		if err := srv.Serve(l); err != nil {
			log.Printf("teams: %v", err)
		}
	}()
}

func (s *Server) peerSession(pid int, ss []tmux.Session) string {
	if pid <= 1 {
		return ""
	}
	byPID := map[int]string{}
	for name, pids := range tmux.PanePIDs() {
		for _, p := range pids {
			byPID[p] = name
		}
	}
	if name := subagent.AncestorPane(pid, byPID); name != "" {
		return name
	}
	// A shared Codex app-server may be outside tmux. Only accept an exact,
	// unique match with a live conversation, never a directory or pane hint.
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return ""
	}
	thread := ""
	for _, pair := range strings.Split(string(env), "\x00") {
		if v, ok := strings.CutPrefix(pair, "CODEX_THREAD_ID="); ok {
			thread = v
		}
	}
	if !resumeRe.MatchString(thread) {
		return ""
	}
	match := ""
	for _, x := range ss {
		kind, id, _ := s.conversation(x.Name)
		if kind == "codex" && id == thread {
			if match != "" {
				return ""
			}
			p, err := s.agentPane(x.Name)
			if err != nil || p.Command != "codex" {
				return ""
			}
			match = x.Name
		}
	}
	return match
}

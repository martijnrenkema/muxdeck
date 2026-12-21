//go:build !linux

package server

import "github.com/josecarlosrivas/muxdeck/internal/tmux"

// The local agent adapters require Linux.
func (*Server) startTeamSocket(string)                 {}
func (*Server) peerSession(int, []tmux.Session) string { return "" }

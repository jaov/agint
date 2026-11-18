package api

import (
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"agint/internal/db"
	"agint/internal/git"
	"agint/internal/webhook"
)

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// postReceive accepts push notifications from bare repository hooks. It is
// reachable only from loopback.
func (s *Server) postReceive(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Repo    string `json:"repo"`
		OldRev  string `json:"oldrev"`
		NewRev  string `json:"newrev"`
		RefName string `json:"refname"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	owner, name, ok := strings.Cut(strings.TrimSpace(req.Repo), "/")
	if !ok || !git.ValidName(owner) || !git.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid repo")
		return
	}
	if !strings.HasPrefix(req.RefName, "refs/") || !git.ValidRef(strings.TrimPrefix(req.RefName, "refs/")) {
		writeError(w, http.StatusBadRequest, "invalid refname")
		return
	}
	if !objectID.MatchString(req.OldRev) || !objectID.MatchString(req.NewRev) {
		writeError(w, http.StatusBadRequest, "invalid revisions")
		return
	}
	if _, err := s.db.RepoByOwnerName(r.Context(), owner, name); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "repository not found")
			return
		}
		s.internalError(w, "lookup repository", err)
		return
	}

	accepted := s.hooks.Enqueue(webhook.Event{
		Repo:       owner + "/" + name,
		OldRev:     req.OldRev,
		NewRev:     req.NewRev,
		RefName:    req.RefName,
		ReceivedAt: time.Now().UTC(),
	})
	writeJSON(w, http.StatusAccepted, map[string]bool{"queued": accepted})
}

// isLoopback reports whether addr (host:port) is a loopback address.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

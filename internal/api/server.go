// Package api exposes the JSON and internal hook endpoints over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"agint/internal/auth"
	"agint/internal/db"
	"agint/internal/git"
	"agint/internal/webhook"
)

// Enqueuer accepts push events. The webhook dispatcher satisfies it.
type Enqueuer interface {
	Enqueue(webhook.Event) bool
}

// Server wires the database and git store into HTTP handlers.
type Server struct {
	db     *db.DB
	store  *git.Store
	hooks  Enqueuer
	log    *slog.Logger
	router http.Handler
}

// New builds the router. The returned server is ready to serve.
func New(database *db.DB, store *git.Store, hooks Enqueuer, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{db: database, store: store, hooks: hooks, log: logger}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/repos", s.authenticated(s.createRepo))
	mux.HandleFunc("POST /api/v1/keys", s.authenticated(s.addKey))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/issues", s.authenticated(s.createIssue))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/issues", s.authenticated(s.listIssues))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/issues/{number}", s.authenticated(s.getIssue))
	mux.HandleFunc("PATCH /api/v1/repos/{owner}/{name}/issues/{number}", s.authenticated(s.updateIssue))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/pulls", s.authenticated(s.createPull))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/pulls", s.authenticated(s.listPulls))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/pulls/{number}", s.authenticated(s.getPull))
	mux.HandleFunc("PATCH /api/v1/repos/{owner}/{name}/pulls/{number}", s.authenticated(s.updatePull))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/pulls/{number}/refresh", s.authenticated(s.refreshPull))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/pulls/{number}/merge", s.authenticated(s.mergePull))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/pulls/{number}/diff", s.authenticated(s.pullDiff))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/pulls/{number}/patch", s.authenticated(s.pullPatch))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/pulls/{number}/revisions", s.authenticated(s.pullRevisions))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/stat/{base}/{head}", s.authenticated(s.stat))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/diff/{base}/{head}", s.authenticated(s.diff))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/patch", s.authenticated(s.applyPatch))
	mux.HandleFunc("POST /api/v1/repos/{owner}/{name}/webhooks", s.authenticated(s.createWebhook))
	mux.HandleFunc("POST /internal/hooks/post-receive", s.postReceive)

	s.router = s.recoverPanics(mux)
	return s
}

// Handler serves the API.
func (s *Server) Handler() http.Handler { return s.router }

type userKey struct{}

func userFrom(ctx context.Context) db.User {
	user, _ := ctx.Value(userKey{}).(db.User)
	return user
}

func (s *Server) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		user, err := s.db.UserByTokenHash(r.Context(), auth.HashToken(token))
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusUnauthorized, "invalid bearer token")
				return
			}
			s.internalError(w, "authenticate", err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, user)))
	}
}

func bearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	return token, token != ""
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic serving request", "method", r.Method, "path", r.URL.Path, "panic", v)
				writeError(w, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) internalError(w http.ResponseWriter, action string, err error) {
	s.log.Error("request failed", "action", action, "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return json.NewDecoder(r.Body).Decode(dst)
}

func isBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

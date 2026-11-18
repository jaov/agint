package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"agint/internal/db"
	"agint/internal/git"
	"agint/internal/webhook"
)

const maxJSONBody = 1 << 20
const maxPatchBody = 4 << 20

func (s *Server) createRepo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string `json:"name"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if !git.ValidName(name) {
		writeError(w, http.StatusBadRequest, "repository name must match ^[a-zA-Z0-9][a-zA-Z0-9_-]*$")
		return
	}
	branch := strings.TrimSpace(req.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	if !git.ValidRef(branch) {
		writeError(w, http.StatusBadRequest, "invalid default branch")
		return
	}

	user := userFrom(r.Context())
	if _, err := s.db.RepoByOwnerName(r.Context(), user.Username, name); err == nil {
		writeError(w, http.StatusConflict, "repository already exists")
		return
	} else if !errors.Is(err, db.ErrNotFound) {
		s.internalError(w, "lookup repository", err)
		return
	}

	dir, err := s.store.InitBare(r.Context(), user.Username, name, branch)
	if err != nil {
		if errors.Is(err, git.ErrExists) {
			writeError(w, http.StatusConflict, "repository already exists")
			return
		}
		s.internalError(w, "init repository", err)
		return
	}
	if _, err := s.db.CreateRepo(r.Context(), user.ID, name, branch); err != nil {
		_ = os.RemoveAll(dir)
		if db.IsConflict(err) {
			writeError(w, http.StatusConflict, "repository already exists")
			return
		}
		s.internalError(w, "record repository", err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{
		"owner":          user.Username,
		"name":           name,
		"default_branch": branch,
	})
}

func (s *Server) addKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PublicKey string `json:"public_key"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	publicKey := strings.TrimSpace(req.PublicKey)
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(publicKey))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid SSH public key")
		return
	}
	normalized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed)))
	fingerprint := ssh.FingerprintSHA256(parsed)

	user := userFrom(r.Context())
	key, err := s.db.AddSSHKey(r.Context(), user.ID, normalized, fingerprint)
	if err != nil {
		if db.IsConflict(err) {
			writeError(w, http.StatusConflict, "SSH key already registered")
			return
		}
		s.internalError(w, "add SSH key", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          key.ID,
		"fingerprint": key.Fingerprint,
	})
}

func (s *Server) stat(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	base, head := refParams(r)
	out, err := s.store.Stat(r.Context(), s.store.RepoDir(repo.Owner, repo.Name), base, head)
	if err != nil {
		s.gitError(w, "diff --stat", err)
		return
	}
	writeText(w, out)
}

func (s *Server) diff(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	contextLines := 3
	if raw := r.URL.Query().Get("u"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > 25 {
			writeError(w, http.StatusBadRequest, "u must be an integer between 0 and 25")
			return
		}
		contextLines = parsed
	}
	base, head := refParams(r)
	out, err := s.store.UnifiedDiff(r.Context(), s.store.RepoDir(repo.Owner, repo.Name), base, head, contextLines)
	if err != nil {
		s.gitError(w, "diff", err)
		return
	}
	writeText(w, out)
}

func (s *Server) applyPatch(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	if userFrom(r.Context()).ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the repository owner may write")
		return
	}
	query := r.URL.Query()
	base := query.Get("base")
	if base == "" {
		base = repo.DefaultBranch
	}
	branch := query.Get("branch")
	if branch == "" {
		branch = base
	}
	message := query.Get("message")

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPatchBody))
	if err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "patch body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "could not read patch body")
		return
	}

	user := userFrom(r.Context())
	result, err := s.store.ApplyPatch(
		r.Context(),
		s.store.RepoDir(repo.Owner, repo.Name),
		base, branch, message,
		user.Username, user.Username+"@forge",
		body,
	)
	if err != nil {
		var conflict *git.ConflictError
		switch {
		case errors.As(err, &conflict):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "patch_conflict",
				"files":  conflict.Files,
				"detail": conflict.Detail,
			})
		case errors.Is(err, git.ErrInvalidRef):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, git.ErrNoChanges):
			writeError(w, http.StatusUnprocessableEntity, err.Error())
		case errors.Is(err, git.ErrBranchMoved):
			writeError(w, http.StatusConflict, "branch moved while applying patch; retry from a fresh base")
		default:
			s.internalError(w, "apply patch", err)
		}
		return
	}

	repoName := repo.Owner + "/" + repo.Name
	s.hooks.Enqueue(webhook.Event{
		Repo:    repoName,
		OldRev:  result.OldRev,
		NewRev:  result.NewRev,
		RefName: "refs/heads/" + result.Branch,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"branch": result.Branch,
		"base":   result.Base,
		"commit": result.NewRev,
		"oldrev": result.OldRev,
		"files":  result.Files,
	})
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	if userFrom(r.Context()).ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the repository owner may manage webhooks")
		return
	}
	var req struct {
		TargetURL string `json:"target_url"`
		Secret    string `json:"secret"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	target := strings.TrimSpace(req.TargetURL)
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		writeError(w, http.StatusBadRequest, "target_url must be an absolute http or https URL")
		return
	}

	secret := strings.TrimSpace(req.Secret)
	if secret == "" {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			s.internalError(w, "generate webhook secret", err)
			return
		}
		secret = hex.EncodeToString(buf[:])
	}

	hook, err := s.db.CreateWebhook(r.Context(), repo.ID, target, secret)
	if err != nil {
		s.internalError(w, "create webhook", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         hook.ID,
		"target_url": hook.TargetURL,
		"secret":     hook.Secret,
	})
}

// repoFromPath resolves {owner}/{name}. Invalid or unknown repos are 404 so
// callers learn nothing about what exists.
func (s *Server) repoFromPath(w http.ResponseWriter, r *http.Request) (db.Repo, bool) {
	owner := r.PathValue("owner")
	name := r.PathValue("name")
	if !git.ValidName(owner) || !git.ValidName(name) {
		writeError(w, http.StatusNotFound, "repository not found")
		return db.Repo{}, false
	}
	repo, err := s.db.RepoByOwnerName(r.Context(), owner, name)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "repository not found")
			return db.Repo{}, false
		}
		s.internalError(w, "lookup repository", err)
		return db.Repo{}, false
	}
	return repo, true
}

func (s *Server) gitError(w http.ResponseWriter, action string, err error) {
	if errors.Is(err, git.ErrInvalidRef) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.internalError(w, action, err)
}

func refParams(r *http.Request) (base, head string) {
	base = r.PathValue("base")
	head = r.PathValue("head")
	q := r.URL.Query()
	if q.Get("base") != "" {
		base = q.Get("base")
	}
	if q.Get("head") != "" {
		head = q.Get("head")
	}
	return base, head
}

func writeText(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

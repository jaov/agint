package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"agint/internal/db"
	"agint/internal/git"
)

const (
	maxPullTitle = 200
	maxPullBody  = 64 << 10
	maxPullLines = 200
	maxPullFiles = 10
)

type pullSummary struct {
	Repo      string `json:"repo"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Author    string `json:"author"`
	Base      string `json:"base"`
	Head      string `json:"head"`
	BaseSHA   string `json:"base_sha"`
	HeadSHA   string `json:"head_sha"`
	HeadRef   string `json:"head_ref"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Files     int    `json:"files"`
	CreatedAt string `json:"created_at"`
	MergedAt  string `json:"merged_at,omitempty"`
	MergedSHA string `json:"merged_sha,omitempty"`
}

type pullDetail struct {
	pullSummary
	Body string `json:"body"`
}

type pullRevision struct {
	HeadSHA   string `json:"head_sha"`
	Ref       string `json:"ref"`
	CreatedAt string `json:"created_at"`
}

func pullRef(number int64) string {
	return fmt.Sprintf("refs/pulls/%d/head", number)
}

func pullRevisionRef(number int64, sha string) string {
	return fmt.Sprintf("refs/pulls/%d/revisions/%s", number, sha)
}

func pullSummaryFor(repo db.Repo, pull db.Pull) pullSummary {
	return pullSummary{
		Repo:      repo.Owner + "/" + repo.Name,
		Number:    pull.Number,
		Title:     pull.Title,
		State:     pull.State,
		Author:    pull.Author,
		Base:      pull.BaseBranch,
		Head:      pull.HeadBranch,
		BaseSHA:   pull.BaseSHA,
		HeadSHA:   pull.HeadSHA,
		HeadRef:   pullRef(pull.Number),
		Additions: pull.Additions,
		Deletions: pull.Deletions,
		Files:     pull.Files,
		CreatedAt: pull.CreatedAt,
		MergedAt:  pull.MergedAt,
		MergedSHA: pull.MergedSHA,
	}
}

func pullDetailFor(repo db.Repo, pull db.Pull) pullDetail {
	return pullDetail{pullSummary: pullSummaryFor(repo, pull), Body: pull.Body}
}

func (s *Server) createPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Base  string `json:"base"`
		Head  string `json:"head"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	title := strings.TrimSpace(req.Title)
	head := strings.TrimSpace(req.Head)
	base := strings.TrimSpace(req.Base)
	if base == "" {
		base = repo.DefaultBranch
	}
	switch {
	case title == "":
		writeError(w, http.StatusBadRequest, "title is required")
		return
	case len(title) > maxPullTitle:
		writeError(w, http.StatusBadRequest, "title is too long")
		return
	case len(req.Body) > maxPullBody:
		writeError(w, http.StatusBadRequest, "body is too long")
		return
	case head == "":
		writeError(w, http.StatusBadRequest, "head is required")
		return
	case base == head:
		writeError(w, http.StatusBadRequest, "base and head must differ")
		return
	}

	repoDir := s.store.RepoDir(repo.Owner, repo.Name)
	baseSHA, err := s.store.BranchCommit(r.Context(), repoDir, base)
	if err != nil {
		s.gitError(w, "resolve base branch", err)
		return
	}
	headSHA, err := s.store.BranchCommit(r.Context(), repoDir, head)
	if err != nil {
		s.gitError(w, "resolve head branch", err)
		return
	}
	stats, err := s.store.DiffStats(r.Context(), repoDir, baseSHA, headSHA)
	if err != nil {
		s.internalError(w, "compute pull stats", err)
		return
	}
	if pullEmpty(baseSHA, headSHA, stats) {
		writeError(w, http.StatusUnprocessableEntity, "pull request has no changes")
		return
	}
	if !s.checkPullSize(w, stats) {
		return
	}

	user := userFrom(r.Context())
	pull, err := s.db.CreatePull(r.Context(), repo.ID, user.ID, title, req.Body, base, baseSHA, head, headSHA,
		stats.Additions, stats.Deletions, stats.Files)
	if err != nil {
		s.internalError(w, "create pull", err)
		return
	}
	pull.Author = user.Username
	if err := s.store.WriteRef(r.Context(), repoDir, pullRef(pull.Number), headSHA); err != nil {
		s.internalError(w, "record pull ref", err)
		return
	}
	if err := s.store.WriteRef(r.Context(), repoDir, pullRevisionRef(pull.Number, headSHA), headSHA); err != nil {
		s.internalError(w, "record pull revision ref", err)
		return
	}
	writeJSON(w, http.StatusCreated, pullDetailFor(repo, pull))
}

func (s *Server) listPulls(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	switch state {
	case "":
		state = db.PullOpen
	case "all":
		state = ""
	case db.PullOpen, db.PullMerged, db.PullClosed:
	default:
		writeError(w, http.StatusBadRequest, "state must be open, merged, closed, or all")
		return
	}
	pulls, err := s.db.PullsByRepo(r.Context(), repo.ID, state)
	if err != nil {
		s.internalError(w, "list pulls", err)
		return
	}
	summaries := make([]pullSummary, 0, len(pulls))
	for _, pull := range pulls {
		summaries = append(summaries, pullSummaryFor(repo, pull))
	}
	writeJSON(w, http.StatusOK, summaries)
}

func (s *Server) getPull(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, pullDetailFor(repo, pull))
}

func (s *Server) updatePull(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	user := userFrom(r.Context())
	if user.ID != pull.AuthorID && user.ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the author or repository owner may update the pull request")
		return
	}
	if pull.State == db.PullMerged {
		writeError(w, http.StatusConflict, "merged pull requests cannot change state")
		return
	}

	var req struct {
		State string `json:"state"`
	}
	if err := decodeJSON(w, r, maxJSONBody, &req); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	state := strings.TrimSpace(req.State)
	if state != db.PullOpen && state != db.PullClosed {
		writeError(w, http.StatusBadRequest, "state must be open or closed")
		return
	}
	updated, err := s.db.SetPullState(r.Context(), repo.ID, pull.Number, state)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusConflict, "pull request is already merged")
			return
		}
		s.internalError(w, "update pull", err)
		return
	}
	writeJSON(w, http.StatusOK, pullDetailFor(repo, updated))
}

func (s *Server) refreshPull(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	user := userFrom(r.Context())
	if user.ID != pull.AuthorID && user.ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the author or repository owner may refresh the pull request")
		return
	}
	if pull.State != db.PullOpen {
		writeError(w, http.StatusConflict, "only open pull requests can be refreshed")
		return
	}

	repoDir := s.store.RepoDir(repo.Owner, repo.Name)
	baseSHA, err := s.store.BranchCommit(r.Context(), repoDir, pull.BaseBranch)
	if err != nil {
		s.gitError(w, "resolve base branch", err)
		return
	}
	headSHA, err := s.store.BranchCommit(r.Context(), repoDir, pull.HeadBranch)
	if err != nil {
		s.gitError(w, "resolve head branch", err)
		return
	}
	stats, err := s.store.DiffStats(r.Context(), repoDir, baseSHA, headSHA)
	if err != nil {
		s.internalError(w, "compute pull stats", err)
		return
	}
	if pullEmpty(baseSHA, headSHA, stats) {
		writeError(w, http.StatusUnprocessableEntity, "pull request has no changes")
		return
	}
	if !s.checkPullSize(w, stats) {
		return
	}

	updated, err := s.db.RefreshPull(r.Context(), repo.ID, pull.Number, baseSHA, headSHA,
		stats.Additions, stats.Deletions, stats.Files)
	if err != nil {
		s.internalError(w, "refresh pull", err)
		return
	}
	if err := s.store.WriteRef(r.Context(), repoDir, pullRef(pull.Number), headSHA); err != nil {
		s.internalError(w, "update pull ref", err)
		return
	}
	if err := s.store.WriteRef(r.Context(), repoDir, pullRevisionRef(pull.Number, headSHA), headSHA); err != nil {
		s.internalError(w, "update pull revision ref", err)
		return
	}
	writeJSON(w, http.StatusOK, pullDetailFor(repo, updated))
}

func (s *Server) mergePull(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	if userFrom(r.Context()).ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the repository owner may merge")
		return
	}
	if pull.State != db.PullOpen {
		writeError(w, http.StatusConflict, "only open pull requests can be merged")
		return
	}

	repoDir := s.store.RepoDir(repo.Owner, repo.Name)
	baseSHA, err := s.store.BranchCommit(r.Context(), repoDir, pull.BaseBranch)
	if err != nil {
		s.gitError(w, "resolve base branch", err)
		return
	}
	exists, err := s.store.CommitExists(r.Context(), repoDir, pull.HeadSHA)
	if err != nil {
		s.internalError(w, "check pull head", err)
		return
	}
	if !exists {
		writeError(w, http.StatusConflict, "pull head commit no longer exists")
		return
	}
	fastForward, err := s.store.IsAncestor(r.Context(), repoDir, baseSHA, pull.HeadSHA)
	if err != nil {
		s.internalError(w, "check fast-forward", err)
		return
	}
	if !fastForward {
		writeError(w, http.StatusConflict, "rebase_required: base branch has moved past the pull head")
		return
	}
	stats, err := s.store.DiffStats(r.Context(), repoDir, baseSHA, pull.HeadSHA)
	if err != nil {
		s.internalError(w, "compute merge stats", err)
		return
	}
	if !s.checkPullSize(w, stats) {
		return
	}

	if err := s.store.FastForward(r.Context(), repoDir, pull.BaseBranch, pull.HeadSHA, baseSHA); err != nil {
		if errors.Is(err, git.ErrBranchMoved) {
			writeError(w, http.StatusConflict, "base branch moved while merging; retry")
			return
		}
		s.internalError(w, "merge pull", err)
		return
	}
	merged, err := s.db.MergePull(r.Context(), repo.ID, pull.Number, baseSHA, pull.HeadSHA,
		stats.Additions, stats.Deletions, stats.Files)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusConflict, "pull request is no longer open")
			return
		}
		s.internalError(w, "record merge", err)
		return
	}
	writeJSON(w, http.StatusOK, pullDetailFor(repo, merged))
}

func (s *Server) pullDiff(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	contextLines, ok := parseContextLines(w, r)
	if !ok {
		return
	}
	out, err := s.store.UnifiedDiff(r.Context(), s.store.RepoDir(repo.Owner, repo.Name), pull.BaseSHA, pull.HeadSHA, contextLines)
	if err != nil {
		s.gitError(w, "pull diff", err)
		return
	}
	w.Header().Set("Content-Type", "text/x-diff; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *Server) pullPatch(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	out, err := s.store.FormatPatch(r.Context(), s.store.RepoDir(repo.Owner, repo.Name), pull.BaseSHA, pull.HeadSHA)
	if err != nil {
		s.gitError(w, "pull patch", err)
		return
	}
	w.Header().Set("Content-Type", "application/mbox; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=\"%s-%s-pull-%d.patch\"", repo.Owner, repo.Name, pull.Number))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *Server) pullRevisions(w http.ResponseWriter, r *http.Request) {
	repo, pull, ok := s.pullFromPath(w, r)
	if !ok {
		return
	}
	revisions, err := s.db.PullRevisions(r.Context(), pull.ID)
	if err != nil {
		s.internalError(w, "list pull revisions", err)
		return
	}
	repoDir := s.store.RepoDir(repo.Owner, repo.Name)
	out := make([]pullRevision, 0, len(revisions))
	for _, revision := range revisions {
		ref := pullRevisionRef(pull.Number, revision.HeadSHA)
		// Repair refs for revisions recorded before revision refs existed.
		if err := s.store.WriteRef(r.Context(), repoDir, ref, revision.HeadSHA); err != nil {
			s.log.Warn("ensure pull revision ref", "ref", ref, "error", err)
		}
		out = append(out, pullRevision{
			HeadSHA:   revision.HeadSHA,
			Ref:       ref,
			CreatedAt: revision.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) pullFromPath(w http.ResponseWriter, r *http.Request) (db.Repo, db.Pull, bool) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return db.Repo{}, db.Pull{}, false
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number < 1 {
		writeError(w, http.StatusBadRequest, "invalid pull request number")
		return db.Repo{}, db.Pull{}, false
	}
	pull, err := s.db.PullByNumber(r.Context(), repo.ID, number)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "pull request not found")
			return db.Repo{}, db.Pull{}, false
		}
		s.internalError(w, "lookup pull", err)
		return db.Repo{}, db.Pull{}, false
	}
	return repo, pull, true
}

func (s *Server) checkPullSize(w http.ResponseWriter, stats git.DiffStats) bool {
	if stats.Additions+stats.Deletions <= maxPullLines && stats.Files <= maxPullFiles {
		return true
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":     "pull_too_large",
		"additions": stats.Additions,
		"deletions": stats.Deletions,
		"files":     stats.Files,
		"max_lines": maxPullLines,
		"max_files": maxPullFiles,
	})
	return false
}

func pullEmpty(baseSHA, headSHA string, stats git.DiffStats) bool {
	return baseSHA == headSHA || (stats.Additions == 0 && stats.Deletions == 0 && stats.Files == 0)
}

func parseContextLines(w http.ResponseWriter, r *http.Request) (int, bool) {
	contextLines := 3
	if raw := r.URL.Query().Get("u"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > 25 {
			writeError(w, http.StatusBadRequest, "u must be an integer between 0 and 25")
			return 0, false
		}
		contextLines = parsed
	}
	return contextLines, true
}

package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"agint/internal/db"
)

const (
	maxIssueTitle = 200
	maxIssueBody  = 64 << 10
)

type issueSummary struct {
	Repo      string `json:"repo"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	ClosedAt  string `json:"closed_at,omitempty"`
}

type issueDetail struct {
	issueSummary
	Body string `json:"body"`
}

func issueSummaryFor(repo db.Repo, issue db.Issue) issueSummary {
	return issueSummary{
		Repo:      repo.Owner + "/" + repo.Name,
		Number:    issue.Number,
		Title:     issue.Title,
		State:     issue.State,
		Author:    issue.Author,
		CreatedAt: issue.CreatedAt,
		ClosedAt:  issue.ClosedAt,
	}
}

func issueDetailFor(repo db.Repo, issue db.Issue) issueDetail {
	return issueDetail{issueSummary: issueSummaryFor(repo, issue), Body: issue.Body}
}

func (s *Server) createIssue(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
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
	switch {
	case title == "":
		writeError(w, http.StatusBadRequest, "title is required")
		return
	case len(title) > maxIssueTitle:
		writeError(w, http.StatusBadRequest, "title is too long")
		return
	case len(req.Body) > maxIssueBody:
		writeError(w, http.StatusBadRequest, "body is too long")
		return
	}

	user := userFrom(r.Context())
	issue, err := s.db.CreateIssue(r.Context(), repo.ID, user.ID, title, req.Body)
	if err != nil {
		s.internalError(w, "create issue", err)
		return
	}
	issue.Author = user.Username
	writeJSON(w, http.StatusCreated, issueDetailFor(repo, issue))
}

func (s *Server) listIssues(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	switch state {
	case "":
		state = db.IssueOpen
	case "all":
		state = ""
	case db.IssueOpen, db.IssueClosed:
	default:
		writeError(w, http.StatusBadRequest, "state must be open, closed, or all")
		return
	}

	issues, err := s.db.IssuesByRepo(r.Context(), repo.ID, state)
	if err != nil {
		s.internalError(w, "list issues", err)
		return
	}
	summaries := make([]issueSummary, 0, len(issues))
	for _, issue := range issues {
		summaries = append(summaries, issueSummaryFor(repo, issue))
	}
	writeJSON(w, http.StatusOK, summaries)
}

func (s *Server) getIssue(w http.ResponseWriter, r *http.Request) {
	repo, number, ok := s.issueFromPath(w, r)
	if !ok {
		return
	}
	issue, err := s.db.IssueByNumber(r.Context(), repo.ID, number)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "issue not found")
			return
		}
		s.internalError(w, "lookup issue", err)
		return
	}
	writeJSON(w, http.StatusOK, issueDetailFor(repo, issue))
}

func (s *Server) updateIssue(w http.ResponseWriter, r *http.Request) {
	repo, number, ok := s.issueFromPath(w, r)
	if !ok {
		return
	}
	issue, err := s.db.IssueByNumber(r.Context(), repo.ID, number)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "issue not found")
			return
		}
		s.internalError(w, "lookup issue", err)
		return
	}
	user := userFrom(r.Context())
	if user.ID != issue.AuthorID && user.ID != repo.OwnerID {
		writeError(w, http.StatusForbidden, "only the author or repository owner may update the issue")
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
	if state != db.IssueOpen && state != db.IssueClosed {
		writeError(w, http.StatusBadRequest, "state must be open or closed")
		return
	}

	updated, err := s.db.SetIssueState(r.Context(), repo.ID, number, state)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "issue not found")
			return
		}
		s.internalError(w, "update issue", err)
		return
	}
	writeJSON(w, http.StatusOK, issueDetailFor(repo, updated))
}

func (s *Server) issueFromPath(w http.ResponseWriter, r *http.Request) (db.Repo, int64, bool) {
	repo, ok := s.repoFromPath(w, r)
	if !ok {
		return db.Repo{}, 0, false
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number < 1 {
		writeError(w, http.StatusBadRequest, "invalid issue number")
		return db.Repo{}, 0, false
	}
	return repo, number, true
}

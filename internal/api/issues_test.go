package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"agint/internal/auth"
	"agint/internal/db"
)

type issueBody struct {
	Repo      string `json:"repo"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	ClosedAt  string `json:"closed_at"`
}

func (e *env) addUser(name string) (db.User, string) {
	e.t.Helper()
	token, hash, err := auth.NewToken()
	if err != nil {
		e.t.Fatal(err)
	}
	user, err := e.db.CreateUser(context.Background(), name, hash)
	if err != nil {
		e.t.Fatal(err)
	}
	return user, token
}

func TestIssuesAPI(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	_, bobToken := e.addUser("bob")
	_, charlieToken := e.addUser("charlie")

	// Any authenticated user may open an issue on someone else's repo.
	resp := e.do(http.MethodPost, "/api/v1/repos/alice/demo/issues", bobToken, map[string]string{
		"title": "first request",
		"body":  "details from bob",
	})
	first := decode[issueBody](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (%+v)", resp.StatusCode, first)
	}
	if first.Number != 1 || first.Author != "bob" || first.State != db.IssueOpen || first.Repo != "alice/demo" {
		t.Fatalf("first issue = %+v", first)
	}
	if first.Body != "details from bob" || first.CreatedAt == "" {
		t.Fatalf("first issue = %+v", first)
	}

	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/issues", e.token, map[string]string{
		"title": "second request",
	})
	second := decode[issueBody](t, resp)
	if resp.StatusCode != http.StatusCreated || second.Number != 2 || second.Author != "alice" {
		t.Fatalf("second issue = %+v (status %d)", second, resp.StatusCode)
	}

	// Anonymous listing is rejected.
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous list status = %d", resp.StatusCode)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues", charlieToken, nil)
	open := decode[[]issueBody](t, resp)
	if resp.StatusCode != http.StatusOK || len(open) != 2 || open[0].Number != 2 || open[1].Number != 1 {
		t.Fatalf("open list = %+v (status %d)", open, resp.StatusCode)
	}
	if open[0].Body != "" {
		t.Fatalf("list should omit bodies, got %q", open[0].Body)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues/1", charlieToken, nil)
	fetched := decode[issueBody](t, resp)
	if resp.StatusCode != http.StatusOK || fetched.Body != "details from bob" {
		t.Fatalf("get issue = %+v (status %d)", fetched, resp.StatusCode)
	}

	// The author can close.
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/issues/1", bobToken, map[string]string{"state": db.IssueClosed})
	closed := decode[issueBody](t, resp)
	if resp.StatusCode != http.StatusOK || closed.State != db.IssueClosed || closed.ClosedAt == "" {
		t.Fatalf("close = %+v (status %d)", closed, resp.StatusCode)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues", e.token, nil)
	open = decode[[]issueBody](t, resp)
	if len(open) != 1 || open[0].Number != 2 {
		t.Fatalf("open after close = %+v", open)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues?state=closed", e.token, nil)
	closedList := decode[[]issueBody](t, resp)
	if len(closedList) != 1 || closedList[0].Number != 1 {
		t.Fatalf("closed list = %+v", closedList)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/issues?state=all", e.token, nil)
	all := decode[[]issueBody](t, resp)
	if len(all) != 2 {
		t.Fatalf("all list = %+v", all)
	}

	// The owner can reopen.
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/issues/1", e.token, map[string]string{"state": db.IssueOpen})
	reopened := decode[issueBody](t, resp)
	if resp.StatusCode != http.StatusOK || reopened.State != db.IssueOpen || reopened.ClosedAt != "" {
		t.Fatalf("reopen = %+v (status %d)", reopened, resp.StatusCode)
	}

	// Unrelated users cannot change state.
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/issues/1", charlieToken, map[string]string{"state": db.IssueClosed})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("charlie close status = %d, want 403", resp.StatusCode)
	}

	// Validation and missing resources.
	for _, test := range []struct {
		name   string
		method string
		path   string
		token  string
		body   any
		want   int
	}{
		{"empty title", http.MethodPost, "/api/v1/repos/alice/demo/issues", e.token, map[string]string{"title": "  "}, http.StatusBadRequest},
		{"long title", http.MethodPost, "/api/v1/repos/alice/demo/issues", e.token, map[string]string{"title": strings.Repeat("x", maxIssueTitle+1)}, http.StatusBadRequest},
		{"bad state", http.MethodPatch, "/api/v1/repos/alice/demo/issues/1", e.token, map[string]string{"state": "merged"}, http.StatusBadRequest},
		{"bad number", http.MethodGet, "/api/v1/repos/alice/demo/issues/nope", e.token, nil, http.StatusBadRequest},
		{"missing issue", http.MethodGet, "/api/v1/repos/alice/demo/issues/99", e.token, nil, http.StatusNotFound},
		{"missing repo", http.MethodGet, "/api/v1/repos/alice/missing/issues", e.token, nil, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			resp := e.do(test.method, test.path, test.token, test.body)
			resp.Body.Close()
			if resp.StatusCode != test.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, test.want)
			}
		})
	}
}

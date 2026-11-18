package db

import (
	"context"
	"fmt"
	"time"
)

// Issue states.
const (
	IssueOpen   = "open"
	IssueClosed = "closed"
)

// Issue is a repo-scoped request, numbered independently per repository.
type Issue struct {
	ID        int64
	RepoID    int64
	Number    int64
	AuthorID  int64
	Author    string
	Title     string
	Body      string
	State     string
	CreatedAt string
	ClosedAt  string
}

// CreateIssue allocates the next number for repoID and inserts the issue.
func (d *DB) CreateIssue(ctx context.Context, repoID, authorID int64, title, body string) (Issue, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return Issue{}, fmt.Errorf("create issue: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var number int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(number), 0) + 1 FROM issues WHERE repo_id = ?`, repoID).Scan(&number); err != nil {
		return Issue{}, fmt.Errorf("create issue: allocate number: %w", err)
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx,
		`INSERT INTO issues (repo_id, number, author_id, title, body, state, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		repoID, number, authorID, title, body, IssueOpen, createdAt)
	if err != nil {
		return Issue{}, fmt.Errorf("create issue: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Issue{}, fmt.Errorf("create issue: last insert id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Issue{}, fmt.Errorf("create issue: commit: %w", err)
	}

	return Issue{
		ID:        id,
		RepoID:    repoID,
		Number:    number,
		AuthorID:  authorID,
		Title:     title,
		Body:      body,
		State:     IssueOpen,
		CreatedAt: createdAt,
	}, nil
}

// IssueByNumber returns one issue with its author's username.
func (d *DB) IssueByNumber(ctx context.Context, repoID, number int64) (Issue, error) {
	row := d.sql.QueryRowContext(ctx,
		`SELECT i.id, i.repo_id, i.number, i.author_id, u.username,
		        i.title, i.body, i.state, i.created_at, COALESCE(i.closed_at, '')
		 FROM issues i JOIN users u ON u.id = i.author_id
		 WHERE i.repo_id = ? AND i.number = ?`, repoID, number)
	issue, err := scanIssue(row)
	if err != nil {
		return Issue{}, notFound(err, fmt.Sprintf("lookup issue %d", number))
	}
	return issue, nil
}

// IssuesByRepo lists issues newest first. An empty state returns all states.
func (d *DB) IssuesByRepo(ctx context.Context, repoID int64, state string) ([]Issue, error) {
	query := `SELECT i.id, i.repo_id, i.number, i.author_id, u.username,
	                 i.title, i.body, i.state, i.created_at, COALESCE(i.closed_at, '')
	          FROM issues i JOIN users u ON u.id = i.author_id
	          WHERE i.repo_id = ?`
	args := []any{repoID}
	if state != "" {
		query += ` AND i.state = ?`
		args = append(args, state)
	}
	query += ` ORDER BY i.number DESC`

	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}
	defer func() { _ = rows.Close() }()

	issues := make([]Issue, 0)
	for rows.Next() {
		issue, err := scanIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("list issues: %w", err)
		}
		issues = append(issues, issue)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}
	return issues, nil
}

// SetIssueState opens or closes an issue and returns the updated row.
func (d *DB) SetIssueState(ctx context.Context, repoID, number int64, state string) (Issue, error) {
	var closedAt any
	if state == IssueClosed {
		closedAt = time.Now().UTC().Format(time.RFC3339)
	}
	res, err := d.sql.ExecContext(ctx,
		`UPDATE issues SET state = ?, closed_at = ? WHERE repo_id = ? AND number = ?`,
		state, closedAt, repoID, number)
	if err != nil {
		return Issue{}, fmt.Errorf("update issue %d: %w", number, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Issue{}, fmt.Errorf("update issue %d: rows affected: %w", number, err)
	}
	if affected == 0 {
		return Issue{}, fmt.Errorf("update issue %d: %w", number, ErrNotFound)
	}
	return d.IssueByNumber(ctx, repoID, number)
}

type scannable interface {
	Scan(dest ...any) error
}

func scanIssue(row scannable) (Issue, error) {
	var issue Issue
	if err := row.Scan(
		&issue.ID, &issue.RepoID, &issue.Number, &issue.AuthorID, &issue.Author,
		&issue.Title, &issue.Body, &issue.State, &issue.CreatedAt, &issue.ClosedAt,
	); err != nil {
		return Issue{}, err
	}
	return issue, nil
}

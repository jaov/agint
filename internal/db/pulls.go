package db

import (
	"context"
	"fmt"
	"time"
)

// Pull states.
const (
	PullOpen   = "open"
	PullMerged = "merged"
	PullClosed = "closed"
)

// Pull is a reviewable, frozen-head code change.
type Pull struct {
	ID         int64
	RepoID     int64
	Number     int64
	AuthorID   int64
	Author     string
	Title      string
	Body       string
	BaseBranch string
	BaseSHA    string
	HeadBranch string
	HeadSHA    string
	State      string
	Additions  int
	Deletions  int
	Files      int
	CreatedAt  string
	MergedAt   string
	MergedSHA  string
}

// PullRevision is one pinned head of a pull request.
type PullRevision struct {
	HeadSHA   string
	CreatedAt string
}

// CreatePull allocates the next number for repoID and records the pull.
func (d *DB) CreatePull(ctx context.Context, repoID, authorID int64, title, body, baseBranch, baseSHA, headBranch, headSHA string, additions, deletions, files int) (Pull, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return Pull{}, fmt.Errorf("create pull: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var number int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(number), 0) + 1 FROM pulls WHERE repo_id = ?`, repoID).Scan(&number); err != nil {
		return Pull{}, fmt.Errorf("create pull: allocate number: %w", err)
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx,
		`INSERT INTO pulls (repo_id, number, author_id, title, body, base_branch, base_sha,
		                    head_branch, head_sha, state, additions, deletions, files, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repoID, number, authorID, title, body, baseBranch, baseSHA,
		headBranch, headSHA, PullOpen, additions, deletions, files, createdAt)
	if err != nil {
		return Pull{}, fmt.Errorf("create pull: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Pull{}, fmt.Errorf("create pull: last insert id: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pull_revisions (pull_id, head_sha, created_at) VALUES (?, ?, ?)`,
		id, headSHA, createdAt); err != nil {
		return Pull{}, fmt.Errorf("create pull: record revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Pull{}, fmt.Errorf("create pull: commit: %w", err)
	}

	return Pull{
		ID:         id,
		RepoID:     repoID,
		Number:     number,
		AuthorID:   authorID,
		Title:      title,
		Body:       body,
		BaseBranch: baseBranch,
		BaseSHA:    baseSHA,
		HeadBranch: headBranch,
		HeadSHA:    headSHA,
		State:      PullOpen,
		Additions:  additions,
		Deletions:  deletions,
		Files:      files,
		CreatedAt:  createdAt,
	}, nil
}

// PullByNumber returns one pull with its author's username.
func (d *DB) PullByNumber(ctx context.Context, repoID, number int64) (Pull, error) {
	row := d.sql.QueryRowContext(ctx,
		`SELECT p.id, p.repo_id, p.number, p.author_id, u.username, p.title, p.body,
		        p.base_branch, p.base_sha, p.head_branch, p.head_sha, p.state,
		        p.additions, p.deletions, p.files, p.created_at,
		        COALESCE(p.merged_at, ''), COALESCE(p.merged_sha, '')
		 FROM pulls p JOIN users u ON u.id = p.author_id
		 WHERE p.repo_id = ? AND p.number = ?`, repoID, number)
	pull, err := scanPull(row)
	if err != nil {
		return Pull{}, notFound(err, fmt.Sprintf("lookup pull %d", number))
	}
	return pull, nil
}

// PullsByRepo lists pulls newest first. Empty state returns all states.
func (d *DB) PullsByRepo(ctx context.Context, repoID int64, state string) ([]Pull, error) {
	query := `SELECT p.id, p.repo_id, p.number, p.author_id, u.username, p.title, p.body,
	                 p.base_branch, p.base_sha, p.head_branch, p.head_sha, p.state,
	                 p.additions, p.deletions, p.files, p.created_at,
	                 COALESCE(p.merged_at, ''), COALESCE(p.merged_sha, '')
	          FROM pulls p JOIN users u ON u.id = p.author_id
	          WHERE p.repo_id = ?`
	args := []any{repoID}
	if state != "" {
		query += ` AND p.state = ?`
		args = append(args, state)
	}
	query += ` ORDER BY p.number DESC`

	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pulls: %w", err)
	}
	defer func() { _ = rows.Close() }()

	pulls := make([]Pull, 0)
	for rows.Next() {
		pull, err := scanPull(rows)
		if err != nil {
			return nil, fmt.Errorf("list pulls: %w", err)
		}
		pulls = append(pulls, pull)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pulls: %w", err)
	}
	return pulls, nil
}

// SetPullState closes or reopens a pull. Merged pulls cannot transition here.
func (d *DB) SetPullState(ctx context.Context, repoID, number int64, state string) (Pull, error) {
	res, err := d.sql.ExecContext(ctx,
		`UPDATE pulls SET state = ? WHERE repo_id = ? AND number = ? AND state != ?`,
		state, repoID, number, PullMerged)
	if err != nil {
		return Pull{}, fmt.Errorf("update pull %d state: %w", number, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Pull{}, fmt.Errorf("update pull %d state: rows affected: %w", number, err)
	}
	if affected == 0 {
		return Pull{}, fmt.Errorf("update pull %d state: %w", number, ErrNotFound)
	}
	return d.PullByNumber(ctx, repoID, number)
}

// RefreshPull re-pins base and head and replaces the statistics.
func (d *DB) RefreshPull(ctx context.Context, repoID, number int64, baseSHA, headSHA string, additions, deletions, files int) (Pull, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return Pull{}, fmt.Errorf("refresh pull: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE pulls SET base_sha = ?, head_sha = ?, additions = ?, deletions = ?, files = ?
		 WHERE repo_id = ? AND number = ? AND state = ?`,
		baseSHA, headSHA, additions, deletions, files, repoID, number, PullOpen)
	if err != nil {
		return Pull{}, fmt.Errorf("refresh pull: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Pull{}, fmt.Errorf("refresh pull: rows affected: %w", err)
	}
	if affected == 0 {
		return Pull{}, fmt.Errorf("refresh pull %d: %w", number, ErrNotFound)
	}

	var pullID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM pulls WHERE repo_id = ? AND number = ?`, repoID, number).Scan(&pullID); err != nil {
		return Pull{}, fmt.Errorf("refresh pull: lookup id: %w", err)
	}
	createdAt := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO pull_revisions (pull_id, head_sha, created_at) VALUES (?, ?, ?)`,
		pullID, headSHA, createdAt); err != nil {
		return Pull{}, fmt.Errorf("refresh pull: record revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Pull{}, fmt.Errorf("refresh pull: commit: %w", err)
	}
	return d.PullByNumber(ctx, repoID, number)
}

// MergePull records a successful merge.
func (d *DB) MergePull(ctx context.Context, repoID, number int64, baseSHA, mergedSHA string, additions, deletions, files int) (Pull, error) {
	mergedAt := time.Now().UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(ctx,
		`UPDATE pulls SET state = ?, merged_at = ?, merged_sha = ?, base_sha = ?,
		                  additions = ?, deletions = ?, files = ?
		 WHERE repo_id = ? AND number = ? AND state = ?`,
		PullMerged, mergedAt, mergedSHA, baseSHA, additions, deletions, files, repoID, number, PullOpen)
	if err != nil {
		return Pull{}, fmt.Errorf("merge pull %d: %w", number, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Pull{}, fmt.Errorf("merge pull %d: rows affected: %w", number, err)
	}
	if affected == 0 {
		return Pull{}, fmt.Errorf("merge pull %d: %w", number, ErrNotFound)
	}
	return d.PullByNumber(ctx, repoID, number)
}

// PullRevisions lists the pinned heads in creation order.
func (d *DB) PullRevisions(ctx context.Context, pullID int64) ([]PullRevision, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT head_sha, created_at FROM pull_revisions WHERE pull_id = ? ORDER BY id`, pullID)
	if err != nil {
		return nil, fmt.Errorf("list pull revisions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	revisions := make([]PullRevision, 0)
	for rows.Next() {
		var revision PullRevision
		if err := rows.Scan(&revision.HeadSHA, &revision.CreatedAt); err != nil {
			return nil, fmt.Errorf("list pull revisions: %w", err)
		}
		revisions = append(revisions, revision)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pull revisions: %w", err)
	}
	return revisions, nil
}

func scanPull(row scannable) (Pull, error) {
	var pull Pull
	if err := row.Scan(
		&pull.ID, &pull.RepoID, &pull.Number, &pull.AuthorID, &pull.Author,
		&pull.Title, &pull.Body, &pull.BaseBranch, &pull.BaseSHA,
		&pull.HeadBranch, &pull.HeadSHA, &pull.State,
		&pull.Additions, &pull.Deletions, &pull.Files, &pull.CreatedAt,
		&pull.MergedAt, &pull.MergedSHA,
	); err != nil {
		return Pull{}, err
	}
	return pull, nil
}

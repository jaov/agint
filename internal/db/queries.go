package db

import (
	"context"
	"fmt"
)

// User is an agint account.
type User struct {
	ID       int64
	Username string
}

// SSHKey is a registered public key.
type SSHKey struct {
	ID          int64
	UserID      int64
	PublicKey   string
	Fingerprint string
}

// Repo is a repository owned by a user.
type Repo struct {
	ID            int64
	OwnerID       int64
	Owner         string
	Name          string
	DefaultBranch string
}

// Webhook is a delivery target for one repository.
type Webhook struct {
	ID        int64
	RepoID    int64
	TargetURL string
	Secret    string
}

// CreateUser inserts an account with an already-hashed API token.
func (d *DB) CreateUser(ctx context.Context, username, tokenHash string) (User, error) {
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO users (username, api_token_hash) VALUES (?, ?)`, username, tokenHash)
	if err != nil {
		return User{}, fmt.Errorf("create user %q: %w", username, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return User{}, fmt.Errorf("create user %q: last insert id: %w", username, err)
	}
	return User{ID: id, Username: username}, nil
}

// UserByUsername looks an account up by its unique username.
func (d *DB) UserByUsername(ctx context.Context, username string) (User, error) {
	row := d.sql.QueryRowContext(ctx, `SELECT id, username FROM users WHERE username = ?`, username)
	var u User
	if err := row.Scan(&u.ID, &u.Username); err != nil {
		return User{}, notFound(err, "lookup user "+username)
	}
	return u, nil
}

// UserByTokenHash looks an account up by the stored token digest.
func (d *DB) UserByTokenHash(ctx context.Context, tokenHash string) (User, error) {
	row := d.sql.QueryRowContext(ctx, `SELECT id, username FROM users WHERE api_token_hash = ?`, tokenHash)
	var u User
	if err := row.Scan(&u.ID, &u.Username); err != nil {
		return User{}, notFound(err, "lookup api token")
	}
	return u, nil
}

// SetUserTokenHash rotates the stored token digest for a user.
func (d *DB) SetUserTokenHash(ctx context.Context, username, tokenHash string) error {
	res, err := d.sql.ExecContext(ctx,
		`UPDATE users SET api_token_hash = ? WHERE username = ?`, tokenHash, username)
	if err != nil {
		return fmt.Errorf("rotate token for user %q: %w", username, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rotate token for user %q: rows affected: %w", username, err)
	}
	if affected == 0 {
		return fmt.Errorf("rotate token for user %q: %w", username, ErrNotFound)
	}
	return nil
}

// AddSSHKey registers a normalized authorized_keys line for a user.
func (d *DB) AddSSHKey(ctx context.Context, userID int64, publicKey, fingerprint string) (SSHKey, error) {
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO ssh_keys (user_id, public_key, fingerprint) VALUES (?, ?, ?)`,
		userID, publicKey, fingerprint)
	if err != nil {
		return SSHKey{}, fmt.Errorf("add ssh key: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return SSHKey{}, fmt.Errorf("add ssh key: last insert id: %w", err)
	}
	return SSHKey{ID: id, UserID: userID, PublicKey: publicKey, Fingerprint: fingerprint}, nil
}

// UserByPublicKey maps a normalized public key back to its owner.
func (d *DB) UserByPublicKey(ctx context.Context, publicKey string) (User, error) {
	row := d.sql.QueryRowContext(ctx,
		`SELECT u.id, u.username FROM ssh_keys k JOIN users u ON u.id = k.user_id WHERE k.public_key = ?`,
		publicKey)
	var u User
	if err := row.Scan(&u.ID, &u.Username); err != nil {
		return User{}, notFound(err, "lookup ssh key")
	}
	return u, nil
}

// CreateRepo inserts the repository row. The caller provisions the bare repo.
func (d *DB) CreateRepo(ctx context.Context, ownerID int64, name, defaultBranch string) (Repo, error) {
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO repositories (name, owner_id, default_branch) VALUES (?, ?, ?)`,
		name, ownerID, defaultBranch)
	if err != nil {
		return Repo{}, fmt.Errorf("create repository %q: %w", name, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Repo{}, fmt.Errorf("create repository %q: last insert id: %w", name, err)
	}
	return Repo{ID: id, OwnerID: ownerID, Name: name, DefaultBranch: defaultBranch}, nil
}

// RepoByOwnerName looks a repository up by owner username and name.
func (d *DB) RepoByOwnerName(ctx context.Context, owner, name string) (Repo, error) {
	row := d.sql.QueryRowContext(ctx,
		`SELECT r.id, r.owner_id, u.username, r.name, r.default_branch
		 FROM repositories r JOIN users u ON u.id = r.owner_id
		 WHERE u.username = ? AND r.name = ?`, owner, name)
	var r Repo
	if err := row.Scan(&r.ID, &r.OwnerID, &r.Owner, &r.Name, &r.DefaultBranch); err != nil {
		return Repo{}, notFound(err, "lookup repository "+owner+"/"+name)
	}
	return r, nil
}

// Repos lists repositories, optionally restricted to one owner. An empty owner
// lists everything.
func (d *DB) Repos(ctx context.Context, owner string) ([]Repo, error) {
	query := `SELECT r.id, r.owner_id, u.username, r.name, r.default_branch
	          FROM repositories r JOIN users u ON u.id = r.owner_id`
	var args []any
	if owner != "" {
		query += ` WHERE u.username = ?`
		args = append(args, owner)
	}
	query += ` ORDER BY u.username, r.name`

	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var repos []Repo
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.ID, &r.OwnerID, &r.Owner, &r.Name, &r.DefaultBranch); err != nil {
			return nil, fmt.Errorf("list repositories: %w", err)
		}
		repos = append(repos, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	return repos, nil
}

// CreateWebhook stores a delivery target.
func (d *DB) CreateWebhook(ctx context.Context, repoID int64, targetURL, secret string) (Webhook, error) {
	res, err := d.sql.ExecContext(ctx,
		`INSERT INTO webhooks (repo_id, target_url, secret) VALUES (?, ?, ?)`,
		repoID, targetURL, secret)
	if err != nil {
		return Webhook{}, fmt.Errorf("create webhook: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Webhook{}, fmt.Errorf("create webhook: last insert id: %w", err)
	}
	return Webhook{ID: id, RepoID: repoID, TargetURL: targetURL, Secret: secret}, nil
}

// WebhooksByRepo returns the delivery targets for one repository.
func (d *DB) WebhooksByRepo(ctx context.Context, repoID int64) ([]Webhook, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, repo_id, target_url, secret FROM webhooks WHERE repo_id = ? ORDER BY id`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list webhooks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hooks []Webhook
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(&w.ID, &w.RepoID, &w.TargetURL, &w.Secret); err != nil {
			return nil, fmt.Errorf("list webhooks: %w", err)
		}
		hooks = append(hooks, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list webhooks: %w", err)
	}
	return hooks, nil
}

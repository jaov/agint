// Command agint is a minimal, agent-first Git forge: embedded SSH transport,
// JSON over HTTP, and bare repositories on disk.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/crypto/ssh"

	"agint/internal/app"
	"agint/internal/auth"
	"agint/internal/db"
	"agint/internal/git"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "agint: %v\n", err)
		os.Exit(1)
	}
}

const usage = `agint is a small Git forge for agents.

Usage:
  agint [serve] [flags]                 run the SSH and HTTP servers
  agint user create -username NAME      create a user and print its API token
  agint user token -username NAME       rotate and print a user's API token
  agint key add -username NAME -key F   register an SSH public key (F or "-" for stdin)
  agint repo list [-owner NAME]         list repositories

Serve flags (env in parentheses):
  -data-dir DIR    database, repositories, host key   (AGINT_DATA_DIR, default "data")
  -ssh-addr ADDR   SSH listen address                 (AGINT_SSH_ADDR, default ":2222")
  -http-addr ADDR  HTTP listen address                (AGINT_HTTP_ADDR, default ":8080")
  -host-key PATH   SSH host key path                  (AGINT_HOST_KEY, default <data-dir>/host_key)

Other env:
  AGINT_INTERNAL_URL  base URL push hooks should call (default derived from -http-addr)
  AGINT_LOG_LEVEL     debug, info, warn, or error (default info)
`

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return serve(nil, stdout, stderr)
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stdout, stderr)
	case "user":
		return userCmd(args[1:], stdout, stderr)
	case "key":
		return keyCmd(args[1:], stdout, stderr)
	case "repo":
		return repoCmd(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		_, err := fmt.Fprint(stdout, usage)
		return err
	default:
		return fmt.Errorf("unknown command %q (try agint help)", args[0])
	}
}

func serve(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", envOr("AGINT_DATA_DIR", "data"), "data directory")
	sshAddr := fs.String("ssh-addr", envOr("AGINT_SSH_ADDR", ":2222"), "SSH listen address")
	httpAddr := fs.String("http-addr", envOr("AGINT_HTTP_ADDR", ":8080"), "HTTP listen address")
	hostKey := fs.String("host-key", envOr("AGINT_HOST_KEY", ""), "SSH host key path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger(stderr)
	application, err := app.New(app.Config{
		DataDir:     *dataDir,
		SSHAddr:     *sshAddr,
		HTTPAddr:    *httpAddr,
		HostKeyPath: *hostKey,
		InternalURL: os.Getenv("AGINT_INTERNAL_URL"),
		Logger:      logger,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("agint listening",
		"ssh", application.SSHAddr(),
		"http", application.HTTPAddr(),
		"data_dir", *dataDir,
	)
	return application.Run(ctx)
}

func userCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: agint user create|token -username NAME")
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("user create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dataDir := fs.String("data-dir", envOr("AGINT_DATA_DIR", "data"), "data directory")
		username := fs.String("username", "", "username")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if !git.ValidName(*username) {
			return fmt.Errorf("username %q must match ^[a-zA-Z0-9][a-zA-Z0-9_-]*$", *username)
		}
		database, err := openDB(*dataDir)
		if err != nil {
			return err
		}
		defer func() { _ = database.Close() }()

		token, hash, err := auth.NewToken()
		if err != nil {
			return err
		}
		if _, err := database.CreateUser(context.Background(), *username, hash); err != nil {
			if db.IsConflict(err) {
				return fmt.Errorf("user %q already exists", *username)
			}
			return err
		}
		fmt.Fprintln(stderr, "created user", *username)
		_, err = fmt.Fprintln(stdout, token)
		return err

	case "token":
		fs := flag.NewFlagSet("user token", flag.ContinueOnError)
		fs.SetOutput(stderr)
		dataDir := fs.String("data-dir", envOr("AGINT_DATA_DIR", "data"), "data directory")
		username := fs.String("username", "", "username")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		database, err := openDB(*dataDir)
		if err != nil {
			return err
		}
		defer func() { _ = database.Close() }()

		token, hash, err := auth.NewToken()
		if err != nil {
			return err
		}
		if err := database.SetUserTokenHash(context.Background(), *username, hash); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return fmt.Errorf("user %q does not exist", *username)
			}
			return err
		}
		fmt.Fprintln(stderr, "rotated token for", *username)
		_, err = fmt.Fprintln(stdout, token)
		return err

	default:
		return fmt.Errorf("unknown user command %q", args[0])
	}
}

func keyCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "add" {
		return errors.New("usage: agint key add -username NAME -key PATH|-")
	}
	fs := flag.NewFlagSet("key add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", envOr("AGINT_DATA_DIR", "data"), "data directory")
	username := fs.String("username", "", "username")
	keyPath := fs.String("key", "-", "public key file, or - for stdin")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	var raw []byte
	var err error
	if *keyPath == "-" {
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	} else {
		raw, err = os.ReadFile(*keyPath)
	}
	if err != nil {
		return fmt.Errorf("read public key: %w", err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return fmt.Errorf("parse public key: %w", err)
	}
	normalized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed)))
	fingerprint := ssh.FingerprintSHA256(parsed)

	database, err := openDB(*dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	user, err := database.UserByUsername(context.Background(), *username)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("user %q does not exist", *username)
		}
		return err
	}
	if _, err := database.AddSSHKey(context.Background(), user.ID, normalized, fingerprint); err != nil {
		if db.IsConflict(err) {
			return fmt.Errorf("key %s is already registered", fingerprint)
		}
		return err
	}
	_, err = fmt.Fprintln(stdout, fingerprint)
	return err
}

func repoCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "list" {
		return errors.New("usage: agint repo list [-owner NAME]")
	}
	fs := flag.NewFlagSet("repo list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", envOr("AGINT_DATA_DIR", "data"), "data directory")
	owner := fs.String("owner", "", "only this owner")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	database, err := openDB(*dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	repos, err := database.Repos(context.Background(), *owner)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if _, err := fmt.Fprintf(stdout, "%s/%s\t%s\n", repo.Owner, repo.Name, repo.DefaultBranch); err != nil {
			return err
		}
	}
	return nil
}

func openDB(dataDir string) (*db.DB, error) {
	database, err := db.Open(context.Background(), filepath.Join(dataDir, "agint.db"))
	if err != nil {
		return nil, err
	}
	return database, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func newLogger(w io.Writer) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("AGINT_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

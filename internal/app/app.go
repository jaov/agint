// Package app wires the database, git store, webhook dispatcher, HTTP API, and
// SSH server into one runnable process.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"agint/internal/api"
	"agint/internal/db"
	"agint/internal/git"
	"agint/internal/ssh"
	"agint/internal/webhook"
)

// Config is the process configuration.
type Config struct {
	DataDir        string
	SSHAddr        string
	HTTPAddr       string
	HostKeyPath    string
	InternalURL    string
	WebhookWorkers int
	Logger         *slog.Logger
}

// App owns every long-lived forge component.
type App struct {
	DB     *db.DB
	Store  *git.Store
	Hooks  *webhook.Dispatcher
	API    *api.Server
	SSH    *ssh.Server
	HTTP   *http.Server
	Logger *slog.Logger

	httpLn net.Listener
}

// New opens the database and constructs the servers. HTTP and SSH are not
// accepting connections yet; Run does that.
func New(cfg Config) (*App, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	if cfg.SSHAddr == "" {
		cfg.SSHAddr = ":2222"
	}
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = ":8080"
	}
	if cfg.HostKeyPath == "" {
		cfg.HostKeyPath = filepath.Join(cfg.DataDir, "host_key")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	database, err := db.Open(context.Background(), filepath.Join(cfg.DataDir, "forge.db"))
	if err != nil {
		return nil, err
	}

	store, err := git.NewStore(cfg.DataDir)
	if err != nil {
		_ = database.Close()
		return nil, err
	}

	dispatcher := webhook.NewDispatcher(
		func(ctx context.Context, repoName string) ([]webhook.Endpoint, error) {
			return webhookEndpoints(ctx, database, repoName)
		},
		webhook.Options{Workers: cfg.WebhookWorkers, Logger: cfg.Logger},
	)

	apiServer := api.New(database, store, dispatcher, cfg.Logger)

	sshd, err := ssh.New(cfg.SSHAddr, cfg.HostKeyPath, database, store, cfg.Logger)
	if err != nil {
		_ = database.Close()
		return nil, err
	}

	httpLn, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("http listen %s: %w", cfg.HTTPAddr, err)
	}

	internalURL := cfg.InternalURL
	if internalURL == "" {
		internalURL = "http://" + loopbackAddr(httpLn.Addr())
	}
	if err := store.WriteInternalURL(internalURL); err != nil {
		_ = httpLn.Close()
		_ = database.Close()
		return nil, err
	}

	return &App{
		DB:     database,
		Store:  store,
		Hooks:  dispatcher,
		API:    apiServer,
		SSH:    sshd,
		HTTP:   &http.Server{Handler: apiServer.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second},
		Logger: cfg.Logger,
		httpLn: httpLn,
	}, nil
}

// HTTPAddr is the actual HTTP address once New has bound its listener.
func (a *App) HTTPAddr() string { return a.httpLn.Addr().String() }

// SSHAddr is the actual SSH address once the listener is bound.
func (a *App) SSHAddr() string { return a.SSH.Addr() }

// Run serves until ctx is canceled or a server fails, then shuts everything
// down. The App cannot be reused afterward.
func (a *App) Run(ctx context.Context) error {
	if err := a.SSH.Listen(); err != nil {
		a.shutdown()
		return err
	}
	a.Hooks.Start(ctx)

	errs := make(chan error, 2)
	go func() { errs <- a.SSH.Serve(ctx) }()
	go func() {
		err := a.HTTP.Serve(a.httpLn)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errs <- err
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}
	a.shutdown()
	return runErr
}

func (a *App) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.HTTP.Shutdown(ctx); err != nil {
		a.Logger.Warn("http shutdown", "error", err)
	}
	if err := a.SSH.Close(); err != nil {
		a.Logger.Warn("ssh shutdown", "error", err)
	}
	a.Hooks.Close()
	if err := a.DB.Close(); err != nil {
		a.Logger.Warn("database close", "error", err)
	}
}

func webhookEndpoints(ctx context.Context, database *db.DB, repoName string) ([]webhook.Endpoint, error) {
	owner, name, ok := strings.Cut(repoName, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("invalid repository name %q", repoName)
	}
	repo, err := database.RepoByOwnerName(ctx, owner, name)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	stored, err := database.WebhooksByRepo(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	endpoints := make([]webhook.Endpoint, 0, len(stored))
	for _, hook := range stored {
		endpoints = append(endpoints, webhook.Endpoint{URL: hook.TargetURL, Secret: hook.Secret})
	}
	return endpoints, nil
}

func cutRepo(repoName string) (owner, name string, ok bool) {
	for i := 0; i < len(repoName); i++ {
		if repoName[i] == '/' {
			return repoName[:i], repoName[i+1:], true
		}
	}
	return "", "", false
}

func loopbackAddr(addr net.Addr) string {
	_, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return net.JoinHostPort("127.0.0.1", port)
}

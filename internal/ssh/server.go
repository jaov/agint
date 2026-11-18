// Package ssh serves Git's smart protocol over an embedded SSH server.
package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"agint/internal/db"
	"agint/internal/git"
)

// Server accepts SSH sessions from authenticated agint users.
type Server struct {
	addr        string
	hostKeyPath string
	db          *db.DB
	store       *git.Store
	cfg         *xssh.ServerConfig
	log         *slog.Logger

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

// New loads (or creates) the host key and prepares the SSH configuration.
func New(addr, hostKeyPath string, database *db.DB, store *git.Store, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	signer, err := loadOrCreateHostKey(hostKeyPath)
	if err != nil {
		return nil, err
	}

	s := &Server{
		addr:        addr,
		hostKeyPath: hostKeyPath,
		db:          database,
		store:       store,
		log:         logger,
		conns:       map[net.Conn]struct{}{},
	}

	s.cfg = &xssh.ServerConfig{
		ServerVersion: "SSH-2.0-agint",
		MaxAuthTries:  6,
		PublicKeyCallback: func(_ xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
			normalized := string(xssh.MarshalAuthorizedKey(key))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			user, err := database.UserByPublicKey(ctx, trimKey(normalized))
			if err != nil {
				return nil, errors.New("unknown public key")
			}
			return &xssh.Permissions{Extensions: map[string]string{
				"user_id":  strconv.FormatInt(user.ID, 10),
				"username": user.Username,
			}}, nil
		},
	}
	s.cfg.AddHostKey(signer)
	return s, nil
}

// Listen binds the configured address. Call it before Serve to learn the
// ephemeral port via Addr.
func (s *Server) Listen() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("ssh listen %s: %w", s.addr, err)
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	return nil
}

// Addr is the bound address, or the configured address before Listen.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return s.addr
	}
	return s.ln.Addr().String()
}

// Serve accepts connections until the listener fails or ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	if err := s.ensureListener(); err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()

	for {
		raw, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("ssh accept: %w", err)
		}
		s.track(raw, true)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(ctx, raw)
		}()
	}
}

func (s *Server) ensureListener() error {
	s.mu.Lock()
	haveListener := s.ln != nil
	s.mu.Unlock()
	if haveListener {
		return nil
	}
	return s.Listen()
}

// Close stops the listener and every live connection, then waits.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.ln != nil {
		_ = s.ln.Close()
	}
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}

func (s *Server) track(conn net.Conn, add bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if add {
		s.conns[conn] = struct{}{}
	} else {
		delete(s.conns, conn)
	}
}

func (s *Server) handleConn(ctx context.Context, raw net.Conn) {
	defer s.track(raw, false)
	defer func() { _ = raw.Close() }()

	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	conn, chans, reqs, err := xssh.NewServerConn(raw, s.cfg)
	if err != nil {
		s.log.Debug("ssh handshake failed", "remote", raw.RemoteAddr(), "error", err)
		return
	}
	_ = raw.SetDeadline(time.Time{})
	defer func() { _ = conn.Close() }()

	userID, _ := strconv.ParseInt(conn.Permissions.Extensions["user_id"], 10, 64)
	username := conn.Permissions.Extensions["username"]
	log := s.log.With("user", username, "remote", conn.RemoteAddr().String())

	go xssh.DiscardRequests(reqs)

	var sessions sync.WaitGroup
	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(xssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		channel, requests, err := newChannel.Accept()
		if err != nil {
			log.Warn("ssh channel accept failed", "error", err)
			continue
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			s.handleSession(ctx, log, channel, requests, userID, username)
		}()
	}
	sessions.Wait()
}

func (s *Server) handleSession(ctx context.Context, log *slog.Logger, channel xssh.Channel, requests <-chan *xssh.Request, userID int64, username string) {
	defer func() { _ = channel.Close() }()

	protocol := ""
	for req := range requests {
		switch req.Type {
		case "env":
			var env struct{ Name, Value string }
			if err := xssh.Unmarshal(req.Payload, &env); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			if env.Name == "GIT_PROTOCOL" {
				protocol = env.Value
			}
			_ = req.Reply(true, nil)
		case "exec":
			var payload struct{ Command string }
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			sendExitStatus(channel, s.runCommand(ctx, log, channel, payload.Command, protocol, userID))
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// runCommand validates and runs exactly one of git's two transport commands.
func (s *Server) runCommand(ctx context.Context, log *slog.Logger, channel xssh.Channel, raw, protocol string, userID int64) int {
	prog, owner, name, err := parseGitCommand(raw)
	if err != nil {
		_, _ = fmt.Fprintf(channel.Stderr(), "agint: %v\n", err)
		return 1
	}
	repo, err := s.db.RepoByOwnerName(ctx, owner, name)
	if err != nil {
		_, _ = fmt.Fprintf(channel.Stderr(), "agint: repository %s/%s not found\n", owner, name)
		return 1
	}
	if prog == "git-receive-pack" && repo.OwnerID != userID {
		_, _ = fmt.Fprintf(channel.Stderr(), "agint: only the repository owner may push\n")
		return 1
	}

	binary, err := exec.LookPath(prog)
	if err != nil {
		log.Error("git transport binary missing", "program", prog, "error", err)
		_, _ = fmt.Fprintf(channel.Stderr(), "agint: %s is not installed\n", prog)
		return 1
	}
	cmd := exec.CommandContext(ctx, binary, s.store.RepoDir(owner, name))
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
	)
	if protocol != "" {
		cmd.Env = append(cmd.Env, "GIT_PROTOCOL="+protocol)
	}
	cmd.Stdin = channel
	cmd.Stdout = channel
	cmd.Stderr = channel

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		log.Error("git transport failed", "program", prog, "repo", owner+"/"+name, "error", err)
		_, _ = fmt.Fprintf(channel.Stderr(), "agint: %v\n", err)
		return 1
	}
	return 0
}

func sendExitStatus(channel xssh.Channel, code int) {
	if code < 0 {
		code = 1
	}
	_, _ = channel.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{uint32(code)}))
}

func trimKey(key string) string {
	for len(key) > 0 && (key[len(key)-1] == '\n' || key[len(key)-1] == '\r') {
		key = key[:len(key)-1]
	}
	return key
}

func loadOrCreateHostKey(path string) (xssh.Signer, error) {
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		signer, err := xssh.ParsePrivateKey(data)
		if err != nil {
			return nil, fmt.Errorf("parse ssh host key %s: %w", path, err)
		}
		return signer, nil
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, fmt.Errorf("read ssh host key %s: %w", path, err)
	}

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ssh host key: %w", err)
	}
	signer, err := xssh.NewSignerFromKey(private)
	if err != nil {
		return nil, fmt.Errorf("build ssh host key: %w", err)
	}
	block, err := xssh.MarshalPrivateKey(private, "")
	if err != nil {
		return nil, fmt.Errorf("marshal ssh host key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create ssh host key dir: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, fmt.Errorf("write ssh host key %s: %w", path, err)
	}
	return signer, nil
}

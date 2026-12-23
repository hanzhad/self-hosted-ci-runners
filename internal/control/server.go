package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
)

const (
	// DefaultTCPAddr is the default loopback TCP listen address for the Control API.
	DefaultTCPAddr = "127.0.0.1:47291"
	// DefaultSocketPath is the default Unix domain socket path for the Control API.
	DefaultSocketPath = "/run/ci-runners/api.sock"
	// DefaultSocketMode is the default permission mode for the Unix socket.
	DefaultSocketMode os.FileMode = 0o660
	// DefaultSocketGroup is the default Unix socket group when running as root.
	DefaultSocketGroup = "ci-api"
)

// Controller exposes daemon status and pause/resume controls to the Control API.
type Controller interface {
	Snapshot() daemon.StatusSnapshot
	Pause() (time.Time, error)
	Resume() error
}

// Options configures the dual TCP + Unix socket Control API server.
type Options struct {
	TCPAddr             string
	AllowNonLoopbackTCP bool
	APIToken            auth.APIToken
	SocketPath          string
	SocketMode          os.FileMode
	SocketGroup         string
	SocketGroupGID      *int
	ReadHeaderTimeout   time.Duration
	ReadTimeout         time.Duration
	WriteTimeout        time.Duration
	IdleTimeout         time.Duration
	Logf                func(string, ...any)
}

// Server serves the Control API over an authenticated loopback TCP listener
// and/or a permission-scoped Unix domain socket.
type Server struct {
	ctrl Controller
	opts Options
	logf func(string, ...any)

	mu          sync.Mutex
	started     bool
	closed      bool
	tcpListener net.Listener
	tcpPort     int
	tcpAddr     string
	tcpServer   *http.Server

	unixListener net.Listener
	socketPath   string
	socketInfo   os.FileInfo
	unixServer   *http.Server

	wg sync.WaitGroup
}

// NewServer constructs a Control API Server after validating options.
func NewServer(ctrl Controller, opts Options) (*Server, error) {
	if ctrl == nil {
		return nil, errors.New("controller must not be nil")
	}

	tcpAddr := strings.TrimSpace(opts.TCPAddr)
	sockPath := strings.TrimSpace(opts.SocketPath)
	if tcpAddr == "" && sockPath == "" {
		return nil, errors.New("at least one of TCPAddr or SocketPath must be configured")
	}

	if tcpAddr != "" {
		if opts.AllowNonLoopbackTCP {
			if _, _, err := net.SplitHostPort(tcpAddr); err != nil {
				return nil, fmt.Errorf("invalid TCP control address %q: %w", tcpAddr, err)
			}
		} else if err := validateLoopbackTCPAddr(tcpAddr); err != nil {
			return nil, err
		}
		if opts.APIToken.Value() == "" {
			return nil, errors.New("api token must not be empty when TCP control server is enabled")
		}
	}

	if opts.SocketMode == 0 {
		opts.SocketMode = DefaultSocketMode
	}
	if opts.ReadHeaderTimeout <= 0 {
		opts.ReadHeaderTimeout = 5 * time.Second
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = 10 * time.Second
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 10 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 60 * time.Second
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	opts.TCPAddr = tcpAddr
	opts.SocketPath = sockPath

	return &Server{
		ctrl: ctrl,
		opts: opts,
		logf: logf,
	}, nil
}

// Start binds the configured TCP and Unix socket listeners and starts serving requests.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return errors.New("control server already started")
	}
	if s.closed {
		return errors.New("control server already closed")
	}

	if s.opts.TCPAddr != "" {
		ln, err := net.Listen("tcp", s.opts.TCPAddr)
		if err != nil {
			return fmt.Errorf("listen tcp %q: %w", s.opts.TCPAddr, err)
		}
		tcpAddr, ok := ln.Addr().(*net.TCPAddr)
		if !ok || tcpAddr.Port <= 0 {
			_ = ln.Close()
			return fmt.Errorf("unexpected tcp listener address %v", ln.Addr())
		}
		s.tcpListener = ln
		s.tcpPort = tcpAddr.Port
		s.tcpAddr = ln.Addr().String()
		s.tcpServer = &http.Server{
			Handler:           s.newTCPHandler(tcpAddr.Port),
			ReadHeaderTimeout: s.opts.ReadHeaderTimeout,
			ReadTimeout:       s.opts.ReadTimeout,
			WriteTimeout:      s.opts.WriteTimeout,
			IdleTimeout:       s.opts.IdleTimeout,
		}
	}

	if s.opts.SocketPath != "" {
		ln, sockInfo, err := listenUnixSocket(s.opts.SocketPath, s.opts.SocketMode, s.opts.SocketGroup, s.opts.SocketGroupGID)
		if err != nil {
			if s.tcpListener != nil {
				_ = s.tcpListener.Close()
				s.tcpListener = nil
			}
			return err
		}
		s.unixListener = ln
		s.socketPath = filepath.Clean(s.opts.SocketPath)
		s.socketInfo = sockInfo
		s.unixServer = &http.Server{
			Handler:           s.newUnixHandler(),
			ReadHeaderTimeout: s.opts.ReadHeaderTimeout,
			ReadTimeout:       s.opts.ReadTimeout,
			WriteTimeout:      s.opts.WriteTimeout,
			IdleTimeout:       s.opts.IdleTimeout,
		}
	}

	s.started = true

	if s.tcpServer != nil && s.tcpListener != nil {
		srv := s.tcpServer
		ln := s.tcpListener
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("tcp control server error: %v", err)
			}
		}()
	}

	if s.unixServer != nil && s.unixListener != nil {
		srv := s.unixServer
		ln := s.unixListener
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("unix control server error: %v", err)
			}
		}()
	}

	return nil
}

// TCPAddr returns the active bound TCP address (including ephemeral :0 port), or "".
func (s *Server) TCPAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tcpAddr
}

// SocketPath returns the active Unix domain socket path, or "".
func (s *Server) SocketPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.socketPath
}

// Shutdown gracefully stops both HTTP servers, removes the Unix socket file, and
// waits for serving goroutines to exit.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	tcpSrv := s.tcpServer
	unixSrv := s.unixServer
	sockPath := s.socketPath
	sockInfo := s.socketInfo
	s.mu.Unlock()

	var errs []error
	if tcpSrv != nil {
		if err := tcpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("shutdown tcp control server: %w", err))
		}
	}
	if unixSrv != nil {
		if err := unixSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("shutdown unix control server: %w", err))
		}
	}

	s.wg.Wait()

	if rmErr := removeOwnedSocket(sockPath, sockInfo); rmErr != nil {
		errs = append(errs, rmErr)
	}

	return errors.Join(errs...)
}

func (s *Server) newTCPHandler(boundPort int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isValidLoopbackHostHeader(r.Host, boundPort) {
			writeJSONError(w, http.StatusForbidden, "forbidden host header")
			return
		}
		if hasForbiddenBrowserHeaders(r.Header) {
			writeJSONError(w, http.StatusForbidden, "browser cross-origin headers are forbidden")
			return
		}
		s.serveRoutes(w, r, true)
	})
}

func (s *Server) newUnixHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveRoutes(w, r, false)
	})
}

func (s *Server) serveRoutes(w http.ResponseWriter, r *http.Request, requireBearer bool) {
	switch r.URL.Path {
	case "/health", "/healthz":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "/status":
		if requireBearer && !s.opts.APIToken.VerifyBearer(r.Header.Get("Authorization")) {
			writeUnauthorized(w)
			return
		}
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		snap := s.ctrl.Snapshot().Clone()
		writeJSON(w, http.StatusOK, snap)

	case "/pause":
		if requireBearer && !s.opts.APIToken.VerifyBearer(r.Header.Get("Authorization")) {
			writeUnauthorized(w)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		pausedAt, err := s.ctrl.Pause()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("pause failed: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"paused":    true,
			"paused_at": pausedAt.UTC().Format(time.RFC3339Nano),
		})

	case "/resume":
		if requireBearer && !s.opts.APIToken.VerifyBearer(r.Header.Get("Authorization")) {
			writeUnauthorized(w)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.ctrl.Resume(); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("resume failed: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"paused": false})

	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func validateLoopbackTCPAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid TCP control address %q: %w", addr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("TCP control address %q must bind to a loopback host", addr)
	}
	return nil
}

func isValidLoopbackHostHeader(hostHeader string, boundPort int) bool {
	if hostHeader == "" || strings.TrimSpace(hostHeader) != hostHeader {
		return false
	}
	portStr := strconv.Itoa(boundPort)
	if host, port, err := net.SplitHostPort(hostHeader); err == nil {
		lower := strings.ToLower(host)
		if lower != "127.0.0.1" && lower != "localhost" && lower != "::1" {
			return false
		}
		return port == portStr
	}

	lower := strings.ToLower(hostHeader)
	return lower == "127.0.0.1" || lower == "localhost" || lower == "[::1]"
}

func hasForbiddenBrowserHeaders(h http.Header) bool {
	if len(h.Values("Origin")) > 0 {
		return true
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "sec-fetch-") {
			return true
		}
	}
	return false
}

func listenUnixSocket(sockPath string, mode os.FileMode, groupName string, explicitGID *int) (net.Listener, os.FileInfo, error) {
	cleanPath := filepath.Clean(sockPath)
	parent := filepath.Dir(cleanPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, nil, fmt.Errorf("create socket parent dir %q: %w", parent, err)
	}

	if info, err := os.Lstat(cleanPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("refusing to overwrite non-socket path %q", cleanPath)
		}
		conn, dialErr := net.DialTimeout("unix", cleanPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("unix socket %q is already in use", cleanPath)
		}
		if !isStaleUnixSocketErr(dialErr) && !errors.Is(dialErr, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("probe existing unix socket %q: %w", cleanPath, dialErr)
		}
		if rmErr := os.Remove(cleanPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("remove stale socket %q: %w", cleanPath, rmErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("stat socket %q: %w", cleanPath, err)
	}

	ln, err := net.Listen("unix", cleanPath)
	if err != nil {
		return nil, nil, fmt.Errorf("listen unix %q: %w", cleanPath, err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}

	sockInfo, statErr := os.Lstat(cleanPath)
	if statErr != nil {
		_ = ln.Close()
		return nil, nil, fmt.Errorf("stat bound unix socket %q: %w", cleanPath, statErr)
	}

	if err := os.Chmod(cleanPath, mode); err != nil {
		_ = ln.Close()
		_ = removeOwnedSocket(cleanPath, sockInfo)
		return nil, nil, fmt.Errorf("chmod unix socket %q: %w", cleanPath, err)
	}

	if explicitGID != nil {
		if err := os.Chown(cleanPath, -1, *explicitGID); err != nil {
			_ = ln.Close()
			_ = removeOwnedSocket(cleanPath, sockInfo)
			return nil, nil, fmt.Errorf("chown unix socket %q to gid %d: %w", cleanPath, *explicitGID, err)
		}
	} else if os.Geteuid() == 0 {
		grp := strings.TrimSpace(groupName)
		if grp == "" {
			grp = DefaultSocketGroup
		}
		if g, err := user.LookupGroup(grp); err == nil {
			if gid, convErr := strconv.Atoi(g.Gid); convErr == nil {
				if chErr := os.Chown(cleanPath, -1, gid); chErr != nil {
					_ = ln.Close()
					_ = removeOwnedSocket(cleanPath, sockInfo)
					return nil, nil, fmt.Errorf("chown unix socket %q to group %q: %w", cleanPath, grp, chErr)
				}
			}
		}
	}

	return ln, sockInfo, nil
}

func removeOwnedSocket(sockPath string, owned os.FileInfo) error {
	if sockPath == "" || owned == nil {
		return nil
	}
	info, err := os.Lstat(sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat unix socket %q: %w", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 || !os.SameFile(owned, info) {
		return nil
	}
	if rmErr := os.Remove(sockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("remove unix socket %q: %w", sockPath, rmErr)
	}
	return nil
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSONError(w, http.StatusUnauthorized, "unauthorized")
}

func writeMethodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"internal marshal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	_, _ = w.Write([]byte("\n"))
}

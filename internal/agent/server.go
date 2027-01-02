package agent

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

const (
	// headerTimeout is how long a client may take for the TLS handshake.
	headerTimeout = 10 * time.Second
	// idleTimeout is how long a connection without requests stays open.
	idleTimeout = 20 * time.Second
	// stopTimeout is how long the requests may take to end when the agent stops.
	stopTimeout = 5 * time.Second

	maxHeader = 16 * 1024
)

// Firebird is what an agent needs of the Firebird side of a stanza. It must be
// safe for concurrent use.
type Firebird interface {
	Version(ctx context.Context) (string, error)
	Check(ctx context.Context) error
	History(ctx context.Context, database string) ([]firebird.HistoryEntry, error)
	Clean(ctx context.Context) error
	Backup(ctx context.Context, database string, level int) (firebird.File, error)
	Export(ctx context.Context, database string) (firebird.File, error)
	Database(ctx context.Context, database string) (firebird.Database, error)
	OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error)
	LockDatabase(ctx context.Context, database string) error
	UnlockDatabase(ctx context.Context, database string) error
	FreeSpace(ctx context.Context) (bytes int64, known bool, err error)
	Receive(ctx context.Context, logical bool, write func(io.Writer) error) (name string, err error)
	Header(ctx context.Context, name string) (firebird.BackupHeader, error)
	Restore(ctx context.Context, database string, names ...string) error
	Import(ctx context.Context, database, name string) error
	Discard(ctx context.Context, name string) error
}

// Server is an agent. It is safe for concurrent use.
type Server struct {
	logger  *slog.Logger
	cfg     *config.AgentConfig
	stanzas map[string]Firebird // by name, those of cfg
	locks   locks
	backups received

	mu       sync.Mutex     // protects stopping, and running.Add
	stopping bool           // it accepts no other request
	running  sync.WaitGroup // the requests
}

// NewServer returns the agent with the settings of cfg, which uses the server
// of each stanza with what open returns. Run runs it.
func NewServer(logger *slog.Logger, cfg *config.AgentConfig, open func(*config.Config) Firebird) *Server {
	s := &Server{logger: logger, cfg: cfg, stanzas: make(map[string]Firebird)}
	for name, stanza := range cfg.Stanzas {
		s.stanzas[name] = open(stanza)
	}
	return s
}

// Run serves the stanzas until ctx is done, which is not an error. It then
// cancels the running requests, and waits until they have unlocked the databases
// and deleted their files. It can run only once.
func (s *Server) Run(ctx context.Context) error {
	pair, clients, err := loadTLS(s.cfg.Listen, "tls-agent-")
	if err != nil {
		return err
	}
	address := net.JoinHostPort(s.cfg.Listen.Address, strconv.Itoa(s.cfg.Listen.Port))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("listen (tls-agent-address, tls-agent-port): %w", err)
	}

	protocols := &http.Protocols{}
	protocols.SetHTTP2(true)
	server := &http.Server{
		Handler:           s.handler(),
		Protocols:         protocols,
		ReadHeaderTimeout: headerTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeader,
		HTTP2:             &http.HTTP2Config{SendPingTimeout: pingEvery, PingTimeout: pingTimeout},
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pair},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clients,
		},
		// Such as a client whose certificate is not good.
		ErrorLog: slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
	// The requests end with a reason that the client can tell its user.
	base, cancelBase := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancelBase(nil)
	server.BaseContext = func(net.Listener) context.Context { return base }
	stopped := make(chan struct{})
	// It runs when ctx is done, unless Serve has failed before; Run waits for it.
	cancel := context.AfterFunc(ctx, func() {
		defer close(stopped)
		s.logger.Info("agent stopping")
		cancelBase(errStopping)
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		if err := server.Shutdown(stopCtx); err != nil {
			s.logger.Debug("closing the connections that are still open", "error", err)
			_ = server.Close() // the listener is closed already
		}
		s.wait()
	})
	s.logger.Info("agent started", "address", listener.Addr().String(), "stanzas", slices.Sorted(maps.Keys(s.cfg.Stanzas)))
	err = server.ServeTLS(listener, "", "")
	if !errors.Is(err, http.ErrServerClosed) {
		if !cancel() {
			<-stopped
		}
		cancelBase(errStopping)
		err = errors.Join(err, server.Close())
		s.wait()
		return fmt.Errorf("serve: %w", err)
	}
	<-stopped
	s.logger.Info("agent stopped")
	return nil
}

var errStopping = errors.New("the agent is stopping")

// begin counts a request, unless the agent is stopping. The request must call
// s.running.Done.
func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopping {
		s.running.Add(1)
	}
	return !s.stopping
}

// wait refuses other requests, and waits for the end of those that are running.
func (s *Server) wait() {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	s.running.Wait()
}

// handler returns the requests that the agent answers.
func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+checkPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("GET "+versionPath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return fb.Version(r.Context())
	}))
	mux.Handle("POST "+spoolPath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return nil, fb.Check(r.Context())
	}))
	mux.Handle("GET "+historyPath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return fb.History(r.Context(), database(r))
	}))
	mux.Handle("POST "+cleanPath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return nil, fb.Clean(r.Context())
	}))
	mux.HandleFunc("POST "+backupPath, s.backup)
	mux.HandleFunc("POST "+exportPath, s.export)
	mux.Handle("GET "+databasePath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return fb.Database(r.Context(), database(r))
	}))
	mux.Handle("GET "+namePath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return ofFile(fb, r, func(file firebird.File) (string, error) { return file.Name(), nil })
	}))
	mux.Handle("GET "+headerPath, s.answer(func(fb Firebird, r *http.Request) (any, error) {
		return ofFile(fb, r, firebird.File.Header)
	}))
	mux.HandleFunc("GET "+dataPath, s.data)
	mux.HandleFunc("POST "+lockPath, s.lock)
	mux.Handle("POST "+unlockPath, s.answer(s.unlock))
	mux.Handle("GET "+allowedPath, s.ifAllowed(s.answer(func(Firebird, *http.Request) (any, error) { return nil, nil })))
	mux.Handle("GET "+freeSpacePath, s.ifAllowed(s.answer(func(fb Firebird, r *http.Request) (any, error) {
		free, known, err := fb.FreeSpace(r.Context())
		return freeSpace{Bytes: free, Known: known}, err
	})))
	mux.Handle("POST "+receivePath, s.ifAllowed(http.HandlerFunc(s.receive)))
	mux.Handle("GET "+receivedHeaderPath, s.ifAllowed(s.answer(s.receivedHeader)))
	mux.Handle("POST "+restorePath, s.ifAllowed(s.answer(s.restore)))
	mux.Handle("POST "+discardPath, s.ifAllowed(s.answer(s.discard)))
	return s.authenticate(mux)
}

// answer answers a request, already authenticated, with what do returns for the
// stanza. The context of the request ends when the client goes away or the
// agent stops.
func (s *Server) answer(do func(Firebird, *http.Request) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, err := do(s.firebird(r), r)
		var data []byte
		if err == nil {
			data, err = json.Marshal(result)
		}
		if err != nil {
			s.failRequest(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(data); err != nil {
			s.logger.Debug("can't answer", "error", err)
		}
	})
}

// errRefused doesn't tell which of the two it is: a client must not learn which
// stanzas there are.
var errRefused = errors.New("it doesn't serve this stanza, or the stanza-key is wrong")

// authenticate lets next answer only the requests of this version of the
// protocol with the key of a stanza.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocolHeader, protocol)
		logger := s.logger.With("client", r.RemoteAddr, "path", r.URL.Path)
		if version := r.Header.Get(protocolHeader); version != protocol {
			logger.Warn("refused a request of another version of the protocol", "protocol", version)
			s.fail(w, http.StatusBadRequest, protocolError(version, protocol))
			return
		}
		name := r.Header.Get(stanzaHeader)
		stanza, known := s.cfg.Stanzas[name]
		var want string
		if known {
			want = string(stanza.StanzaKey)
		}
		// Also for an unknown stanza, so that it takes the same time.
		right := sameKey(r.Header.Get(keyHeader), want)
		if !known || !right {
			logger.Warn("refused a request", "stanza", name, "known-stanza", known)
			s.fail(w, http.StatusForbidden, errRefused)
			return
		}
		if !s.begin() {
			s.fail(w, http.StatusServiceUnavailable, errStopping)
			return
		}
		defer s.running.Done()
		logger.Debug("request", "stanza", name)
		next.ServeHTTP(w, r)
	})
}

// sameKey tells whether the header of a request has a key, in a time that
// doesn't depend on where they differ. No header has an empty key.
func sameKey(header, want string) bool {
	encoded, ok := strings.CutPrefix(header, keyScheme)
	got, err := base64.StdEncoding.DecodeString(encoded)
	gotSum, wantSum := sha256.Sum256(got), sha256.Sum256([]byte(want))
	same := subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) == 1
	return same && ok && err == nil && want != ""
}

// firebird returns the Firebird side of the stanza of a request, already
// authenticated.
func (s *Server) firebird(r *http.Request) Firebird {
	return s.stanzas[r.Header.Get(stanzaHeader)]
}

func database(r *http.Request) string { return r.URL.Query().Get(databaseParameter) }

// failRequest answers with the error of a request, and logs it: the user of the
// client sees it, but that of this machine may have to solve it.
func (s *Server) failRequest(w http.ResponseWriter, r *http.Request, err error) {
	s.fail(w, http.StatusInternalServerError, s.failed(r, err))
}

// failed logs the error of a request and returns it, or errStopping if that is
// why.
func (s *Server) failed(r *http.Request, err error) error {
	if errors.Is(context.Cause(r.Context()), errStopping) {
		err = errStopping
	}
	s.logger.Warn("request failed", "stanza", r.Header.Get(stanzaHeader), "path", r.URL.Path, "error", err)
	return err
}

// fail answers with an error.
func (s *Server) fail(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(newFailure(err)); err != nil {
		s.logger.Debug("can't answer", "error", err)
	}
}

func protocolError(theirs, ours string) error {
	return fmt.Errorf("the other side has the protocol %s and this one the protocol %s: use the same version of FBVault on both machines",
		printable(theirs), ours)
}

// printable returns a version that the other side sent, for errors.
func printable(version string) string {
	if version == "" {
		return "unknown"
	}
	if _, err := strconv.ParseUint(version, 10, 16); err != nil {
		return strconv.Quote(version)
	}
	return version
}

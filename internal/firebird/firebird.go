// Package firebird runs jobs on a Firebird server through its Services API.
package firebird

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nakagami/firebirdsql"
)

// connectTimeout limits the time to connect and log in.
const connectTimeout = 30 * time.Second

// Codes of the Services API (ibase.h), which the driver doesn't export.
const (
	actionNRestore = 21  // isc_action_svc_nrest
	argDatabase    = 106 // isc_spb_dbname
	argBackupFile  = 6   // isc_spb_nbk_file
)

// Server is a Firebird server. It is safe for concurrent use: each call has its
// own connection.
type Server struct {
	address  string
	user     string
	password string
}

// New returns the server at address, as host:port. It doesn't connect.
func New(address, user, password string) *Server {
	return &Server{address: address, user: user, password: password}
}

// Version returns the version of the server, such as "LI-V5.0.4.1812 Firebird
// 5.0".
func (s *Server) Version(ctx context.Context) (version string, err error) {
	err = s.withService(ctx, func(svc *firebirdsql.ServiceManager) error {
		version, err = svc.GetServerVersionString()
		if err != nil {
			return fmt.Errorf("read the version of the server: %w", err)
		}
		return nil
	})
	return version, err
}

// Restore restores a database with nbackup from a chain of backups, the level 0
// first. The paths are those of the server. The database must not exist.
func (s *Server) Restore(ctx context.Context, database string, backups ...string) error {
	request := firebirdsql.NewXPBWriterFromTag(actionNRestore)
	request.PutString(argDatabase, database)
	for _, backup := range backups {
		request.PutString(argBackupFile, backup)
	}
	return s.withService(ctx, func(svc *firebirdsql.ServiceManager) error {
		if err := svc.ServiceStartContext(ctx, request.Bytes()); err != nil {
			return fmt.Errorf("restore with nbackup: %w", oneLine(err))
		}
		// The job ends when its output does.
		if _, err := svc.WaitStringContext(ctx); err != nil {
			return fmt.Errorf("restore with nbackup: %w", oneLine(err))
		}
		return nil
	})
}

func (s *Server) withService(ctx context.Context, do func(*firebirdsql.ServiceManager) error) (err error) {
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	svc, err := firebirdsql.NewServiceManagerContext(connectCtx, s.address, s.user, s.password,
		firebirdsql.GetDefaultServiceManagerOptions())
	if err != nil {
		return fmt.Errorf("connect to the Firebird server %s: %w", s.address, oneLine(err))
	}
	defer func() {
		// After an error the connection may be broken: closing it adds nothing.
		if closeErr := svc.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("disconnect from the Firebird server: %w", closeErr)
		}
	}()
	return do(svc)
}

// lineError is an error of the server, which has a line for each part, on one
// line.
type lineError struct {
	error
}

func oneLine(err error) error { return lineError{err} }

func (e lineError) Error() string {
	lines := strings.FieldsFunc(e.error.Error(), func(r rune) bool { return r == '\n' || r == '\r' })
	return strings.Join(lines, ": ")
}

func (e lineError) Unwrap() error { return e.error }

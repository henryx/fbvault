// Package firebird runs jobs on a Firebird server through its Services API, and
// reads the backup history of its databases.
package firebird

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nakagami/firebirdsql"
)

// connectTimeout limits the time to connect and log in.
const connectTimeout = 30 * time.Second

// closeTimeout limits the time to log out.
const closeTimeout = 10 * time.Second

// Codes of the Services API (ibase.h), which the driver doesn't export.
const (
	actionBackup   = 1   // isc_action_svc_backup
	actionRestore  = 2   // isc_action_svc_restore
	actionNBackup  = 20  // isc_action_svc_nbak
	actionNRestore = 21  // isc_action_svc_nrest
	argDatabase    = 106 // isc_spb_dbname
	argLevel       = 5   // isc_spb_nbk_level
	argBackupFile  = 6   // isc_spb_nbk_file
	argGbakFile    = 5   // isc_spb_bkp_file
	argOptions     = 108 // isc_spb_options

	optionCreate = 0x2000 // isc_spb_res_create: never overwrite
)

// codeNoBase is the error of nbackup when the history of the database has no
// backup of the level below (nbackup_lostrec_db).
const codeNoBase = 337117235

// ErrNoBase is the error of a backup of a database that has none of the level
// below in its history.
var ErrNoBase = errors.New("no backup of the level below in the history of the database")

// Server is a Firebird server. It is safe for concurrent use: each call has its
// own connection.
type Server struct {
	address  string
	user     string
	password string
	// encrypted tells to refuse a connection that is not encrypted.
	encrypted bool
}

var errNotEncrypted = errors.New("the connection is not encrypted, and sql-dsn-encrypt is required: check WireCrypt in the firebird.conf of the server")

// New returns the server at address, as host:port. With encrypted, it refuses a
// connection that is not encrypted. It doesn't connect.
func New(address, user, password string, encrypted bool) *Server {
	return &Server{address: address, user: user, password: password, encrypted: encrypted}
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

// Backup backs up a database with nbackup to a new file: the whole database at
// level 0, the pages changed since the last backup of the level below at the
// others, which fail with ErrNoBase if there is none. The database is an alias
// or a path; the paths are those of the server.
func (s *Server) Backup(ctx context.Context, database, file string, level int) error {
	request := firebirdsql.NewXPBWriterFromTag(actionNBackup)
	request.PutString(argDatabase, database)
	request.PutString(argBackupFile, file)
	request.PutInt32(argLevel, int32(level)) //nolint:gosec // the length of a chain
	err := s.run(ctx, "back up with nbackup", request.Bytes())
	var fbErr *firebirdsql.FbError
	if errors.As(err, &fbErr) && slices.Contains(fbErr.GDSCodes, codeNoBase) {
		return fmt.Errorf("%w: %w", ErrNoBase, err)
	}
	return err
}

// Restore restores a database with nbackup from a chain of backups, the level 0
// first. The database is an alias or a path, and must not exist; the paths are
// those of the server.
func (s *Server) Restore(ctx context.Context, database string, backups ...string) error {
	request := firebirdsql.NewXPBWriterFromTag(actionNRestore)
	request.PutString(argDatabase, database)
	for _, backup := range backups {
		request.PutString(argBackupFile, backup)
	}
	return s.run(ctx, "restore with nbackup", request.Bytes())
}

// Export backs up a database with gbak to a new file. The database is an alias
// or a path; the paths are those of the server.
func (s *Server) Export(ctx context.Context, database, file string) error {
	request := firebirdsql.NewXPBWriterFromTag(actionBackup)
	request.PutString(argDatabase, database)
	request.PutString(argGbakFile, file)
	return s.run(ctx, "back up with gbak", request.Bytes())
}

// Import restores a database with gbak from a file that Export made. The
// database is an alias or a path, and must not exist; the paths are those of
// the server.
func (s *Server) Import(ctx context.Context, database, file string) error {
	request := firebirdsql.NewXPBWriterFromTag(actionRestore)
	request.PutString(argGbakFile, file)
	request.PutString(argDatabase, database)
	request.PutInt32(argOptions, optionCreate)
	return s.run(ctx, "restore with gbak", request.Bytes())
}

// run runs a job on the server and waits for its end. what is for errors.
func (s *Server) run(ctx context.Context, what string, request []byte) error {
	return s.withService(ctx, func(svc *firebirdsql.ServiceManager) error {
		if err := svc.ServiceStartContext(ctx, request); err != nil {
			return fmt.Errorf("%s: %w", what, oneLine(err))
		}
		// The job ends when its output does.
		if _, err := svc.WaitStringContext(ctx); err != nil {
			return fmt.Errorf("%s: %w", what, oneLine(err))
		}
		return nil
	})
}

// withService calls do with a connection to the services of the server, which
// it closes as soon as ctx is done.
func (s *Server) withService(ctx context.Context, do func(*firebirdsql.ServiceManager) error) (err error) {
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	svc, err := firebirdsql.NewServiceManagerContext(connectCtx, s.address, s.user, s.password,
		firebirdsql.GetDefaultServiceManagerOptions())
	if err != nil {
		return fmt.Errorf("connect to the Firebird server %s: %w", s.address, oneLine(err))
	}
	// Some requests of the driver take no context.
	stop := context.AfterFunc(ctx, func() { _ = svc.CloseContext(ctx) })
	defer func() {
		stop()
		if err != nil && ctx.Err() != nil {
			// Not that the connection is closed.
			err = fmt.Errorf("use the Firebird server %s: %w", s.address, ctx.Err())
		}
		closeCtx, cancel := context.WithTimeout(ctx, closeTimeout)
		defer cancel()
		// After an error the connection may be broken: closing it adds nothing.
		if closeErr := svc.CloseContext(closeCtx); closeErr != nil && err == nil {
			err = fmt.Errorf("disconnect from the Firebird server: %w", closeErr)
		}
	}()
	// The driver can't require it here as it does for a database: after the login,
	// but before any request.
	if s.encrypted && svc.WireCipher() == "" {
		return fmt.Errorf("connect to the Firebird server %s: %w", s.address, errNotEncrypted)
	}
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

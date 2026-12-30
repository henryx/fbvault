package firebird

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/nakagami/firebirdsql"
)

// Database is what a server says of one of its databases.
type Database struct {
	Name   string // as the user named it: an alias or a path on the server
	Path   string // of its file, or of the first one, on the server
	Locked bool   // for a copy of its file
}

// Database describes a database, an alias or a path on the server.
func (s *Server) Database(ctx context.Context, database string) (d Database, err error) {
	err = s.withDatabase(ctx, database, func(db *sql.DB) error {
		var state int
		err := db.QueryRowContext(ctx, "SELECT TRIM(MON$DATABASE_NAME), MON$BACKUP_STATE FROM MON$DATABASE").Scan(&d.Path, &state)
		if err != nil {
			return fmt.Errorf("read the state of the database %s: %w", database, oneLine(err))
		}
		d.Name, d.Locked = database, state != 0
		return nil
	})
	return d, err
}

// LockDatabase locks the file of a database, so that it can be copied: the
// server writes the changes to another file until UnlockDatabase. The lock
// outlives the connection. It fails if the database is already locked.
func (s *Server) LockDatabase(ctx context.Context, database string) error {
	return s.alter(ctx, "lock", database, "ALTER DATABASE BEGIN BACKUP")
}

// UnlockDatabase unlocks a database. It returns when the server has merged the
// changes, which takes longer the more they are.
func (s *Server) UnlockDatabase(ctx context.Context, database string) error {
	return s.alter(ctx, "unlock", database, "ALTER DATABASE END BACKUP")
}

func (s *Server) alter(ctx context.Context, what, database, statement string) error {
	return s.withDatabase(ctx, database, func(db *sql.DB) error {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s the database %s: %w", what, database, oneLine(err))
		}
		return nil
	})
}

// Refused tells whether an error is an answer of the server, which then did not
// do what it was asked. After another one, such as a lost connection, it may
// have.
func Refused(err error) bool {
	var fbErr *firebirdsql.FbError
	return errors.As(err, &fbErr) || errors.Is(err, ErrRefused)
}

// ErrRefused marks, for Refused, an error of the server that arrived from
// another machine.
var ErrRefused = errors.New("refused by the server")

// withDatabase calls do with a connection to a database, which it closes as
// soon as ctx is done.
func (s *Server) withDatabase(ctx context.Context, database string, do func(*sql.DB) error) (err error) {
	ctx, release := context.WithCancel(ctx)
	defer release()
	// After a cancellation the driver waits for an answer, which a server that
	// is stuck never gives: closing the connection ends the wait.
	dial := func(dialCtx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(dialCtx, network, address)
		if err == nil {
			context.AfterFunc(ctx, func() { _ = conn.Close() })
		}
		return conn, err
	}
	connector, err := firebirdsql.NewConnector(s.dsn(database), firebirdsql.WithDialer(dial))
	if err != nil {
		// The error may have the DSN, and so the password.
		return fmt.Errorf("connect to the database %s: its name or the server is not valid", database)
	}
	db := sql.OpenDB(connector)
	defer func() {
		if err != nil && ctx.Err() != nil {
			// Not that the connection is closed.
			err = fmt.Errorf("use the database %s: %w", database, ctx.Err())
		}
		if closeErr := db.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("disconnect from the database %s: %w", database, closeErr)
		}
	}()
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := db.PingContext(connectCtx); err != nil {
		// The driver doesn't export this error, which names its own setting.
		if s.encrypted && strings.Contains(err.Error(), "wire_crypt=required") {
			err = errNotEncrypted
		}
		return fmt.Errorf("connect to the database %s: %w", database, oneLine(err))
	}
	return do(db)
}

package firebird

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nakagami/firebirdsql"
)

// HistoryEntry is a run of nbackup that Firebird recorded in a database.
type HistoryEntry struct {
	Number int64     `json:"number"`
	Level  int       `json:"level"`
	Time   time.Time `json:"time"` // in UTC
	GUID   string    `json:"guid"` // as BackupHeader has it
	SCN    int64     `json:"scn"`
	File   string    `json:"file"` // path on the server
}

// The session is in UTC. The cast removes the time zone that the time has from
// Firebird 4, after converting it to that of the session.
const historyQuery = `SELECT RDB$BACKUP_ID, RDB$BACKUP_LEVEL, CAST(RDB$TIMESTAMP AS TIMESTAMP),
	TRIM(RDB$GUID), RDB$SCN, RDB$FILE_NAME
FROM RDB$BACKUP_HISTORY ORDER BY RDB$BACKUP_ID`

// History returns the runs of nbackup on a database, an alias or a path on the
// server, the oldest first.
func (s *Server) History(ctx context.Context, database string) (_ []HistoryEntry, err error) {
	connector, err := firebirdsql.NewConnector(s.dsn(database))
	if err != nil {
		// The error may have the DSN, and so the password.
		return nil, fmt.Errorf("connect to the database %s: its name or the server is not valid", database)
	}
	db := sql.OpenDB(connector)
	defer func() {
		if closeErr := db.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("disconnect from the database %s: %w", database, closeErr)
		}
	}()
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := db.PingContext(connectCtx); err != nil {
		return nil, fmt.Errorf("connect to the database %s: %w", database, oneLine(err))
	}

	major, offset, err := versionAndOffset(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("read the version and clock of the server: %w", oneLine(err))
	}
	history, err := readHistory(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("read the backup history of %s: %w", database, oneLine(err))
	}
	if major < 4 {
		for i := range history {
			history[i].Time = history[i].Time.Add(-offset)
			if history[i].GUID, err = convertGUID3(history[i].GUID); err != nil {
				return nil, fmt.Errorf("read the backup history of %s: %w", database, err)
			}
		}
	}
	return history, nil
}

func readHistory(ctx context.Context, db *sql.DB) (_ []HistoryEntry, err error) {
	rows, err := db.QueryContext(ctx, historyQuery)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	history := []HistoryEntry{}
	for rows.Next() {
		var h HistoryEntry
		var file sql.NullString
		if err := rows.Scan(&h.Number, &h.Level, &h.Time, &h.GUID, &h.SCN, &file); err != nil {
			return nil, err
		}
		h.Time = h.Time.UTC().Truncate(time.Second)
		h.File = file.String
		history = append(history, h)
	}
	return history, rows.Err()
}

// versionAndOffset returns the major version of the server and, if it is 3, what
// to subtract from its times to have them in UTC: it has no time zones, so they
// are local to the server.
func versionAndOffset(ctx context.Context, db *sql.DB) (major int, offset time.Duration, err error) {
	var version string
	var local time.Time
	err = db.QueryRowContext(ctx, `SELECT RDB$GET_CONTEXT('SYSTEM', 'ENGINE_VERSION'),
	CAST(CURRENT_TIMESTAMP AS TIMESTAMP) FROM RDB$DATABASE`).Scan(&version, &local)
	if err != nil {
		return 0, 0, err
	}
	first, _, _ := strings.Cut(version, ".")
	if major, err = strconv.Atoi(first); err != nil {
		return 0, 0, fmt.Errorf("unknown version %q", version)
	}
	return major, roundOffset(time.Until(local)), nil
}

// convertGUID3 converts a GUID that Firebird 3 wrote as text in its history,
// as eight 16-bit numbers, to the usual format, which later versions use too.
func convertGUID3(text string) (string, error) {
	b, err := hex.DecodeString(strings.NewReplacer("{", "", "}", "", "-", "").Replace(text))
	if err != nil || len(b) != 16 {
		return "", fmt.Errorf("%q is not a GUID", text)
	}
	for i := 0; i < len(b); i += 2 {
		b[i], b[i+1] = b[i+1], b[i]
	}
	return formatGUID(b), nil
}

// roundOffset removes from the offset of a server the difference between the
// clocks: every time zone is at a multiple of 15 minutes from UTC.
func roundOffset(offset time.Duration) time.Duration {
	return offset.Round(15 * time.Minute)
}

// dsn returns the DSN of a database for the driver. It has the password.
func (s *Server) dsn(database string) string {
	path := database
	if !strings.HasPrefix(path, "/") {
		path = "/" + path // an alias, or a path on Windows
	}
	u := url.URL{
		Scheme:   "firebird",
		User:     url.UserPassword(s.user, s.password),
		Host:     s.address,
		Path:     path,
		RawQuery: "timezone=UTC",
	}
	return u.String()
}

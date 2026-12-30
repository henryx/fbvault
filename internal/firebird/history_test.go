package firebird

import (
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoundOffset(t *testing.T) {
	for offset, want := range map[time.Duration]time.Duration{
		0:                                0,
		-2 * time.Second:                 0,
		3*time.Hour - time.Second:        3 * time.Hour,
		-(5*time.Hour + 3*time.Second):   -5 * time.Hour,
		5*time.Hour + 45*time.Minute + 1: 5*time.Hour + 45*time.Minute,
	} {
		assert.Equal(t, want, roundOffset(offset))
	}
}

func TestDSN(t *testing.T) {
	const password = "p@ss:w/rd?#&%"
	for database, path := range map[string]string{
		"Sales":               "/Sales",
		"/srv/data/my db.fdb": "/srv/data/my db.fdb",
		"D:/data/a?b.fdb":     "/D:/data/a?b.fdb",
	} {
		u, err := url.Parse(New("[2001:db8::1]:3050", "back up", password, false).dsn(database))
		require.NoError(t, err)
		assert.Equal(t, path, u.Path)
		assert.Equal(t, "[2001:db8::1]:3050", u.Host)
		assert.Equal(t, "back up", u.User.Username())
		got, _ := u.User.Password()
		assert.Equal(t, password, got)
		assert.Equal(t, "timezone=UTC", u.RawQuery)
	}
	assert.Contains(t, New("h:3050", "u", password, true).dsn("Sales"), "wire_crypt=required")
}

// The texts are of RDB$BACKUP_HISTORY in Firebird 3.0.14, and the results of
// the headers of the same backups, one of level 0 and one of level 1.
func TestConvertGUID3(t *testing.T) {
	for text, want := range map[string]string{
		"{6960C700-21D0-496F-6AA0-3BBE582C5F74}": "{C7006960-21D0-496F-A06A-BE3B2C58745F}",
		"{D0EF42D3-09A6-4137-0C9C-986132CEFAA6}": "{42D3D0EF-09A6-4137-9C0C-6198CE32A6FA}",
	} {
		got, err := convertGUID3(text)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, text := range []string{"", "{6960C700}", "{G960C700-21D0-496F-6AA0-3BBE582C5F74}"} {
		_, err := convertGUID3(text)
		assert.Error(t, err)
	}
}

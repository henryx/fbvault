//go:build integration

package firebird

import (
	"os"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testServer returns the server that withservices started.
func testServer(t *testing.T, password string) *Server {
	t.Helper()
	dsn := os.Getenv("TEST_SQL_DSN")
	if dsn == "" {
		t.Skip("TEST_SQL_DSN is not set")
	}
	user, address, _ := strings.Cut(dsn, "@")
	return New(address, user, password, true)
}

func TestVersion(t *testing.T) {
	version, err := testServer(t, os.Getenv("TEST_SQL_PASSWORD")).Version(t.Context())
	require.NoError(t, err)
	assert.Contains(t, version, "Firebird")
}

func TestWrongPassword(t *testing.T) {
	_, err := testServer(t, "wr0ng").Version(t.Context())
	require.ErrorContains(t, err, "user name and password")
	assert.NotContains(t, err.Error(), "wr0ng")
}

func TestRestoreMissingBackup(t *testing.T) {
	spool := os.Getenv("TEST_SPOOL_PATH")
	err := testServer(t, os.Getenv("TEST_SQL_PASSWORD")).
		Restore(t.Context(), path.Join(spool, "missing.fdb"), path.Join(spool, "missing.nbk"))
	require.ErrorContains(t, err, "missing.nbk")
	assert.NotContains(t, err.Error(), "\n")
}

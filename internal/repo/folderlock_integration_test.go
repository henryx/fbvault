//go:build integration

package repo

import (
	"crypto/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/lock"
	"fbvault/internal/sftp"
)

// TestFolderLeaseServer lets many commands, each with its connection, take a
// lock on a real server.
func TestFolderLeaseServer(t *testing.T) {
	host := os.Getenv("TEST_SFTP_HOST")
	if host == "" {
		t.Skip("TEST_SFTP_HOST is not set")
	}
	port, err := strconv.Atoi(os.Getenv("TEST_SFTP_PORT"))
	require.NoError(t, err)
	folder := "test-" + rand.Text() + "/lock"
	var commands []folderRegister
	for range 12 {
		c, err := sftp.New(sftp.Config{
			Host: host, Port: port, User: os.Getenv("TEST_SFTP_USER"),
			PrivateKeyFile: os.Getenv("TEST_SFTP_PRIVATE_KEY_FILE"), KnownHostsFile: os.Getenv("TEST_SFTP_KNOWN_HOSTS_FILE"),
		})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, c.Close()) })
		commands = append(commands, folderRegister{c, folder})
	}
	// together returns the lock of the only command that gets it.
	together := func(evict string) Lock {
		var got atomic.Pointer[Lock]
		var count atomic.Int32
		var wg sync.WaitGroup
		for i, r := range commands {
			wg.Go(func() {
				held, err := takeLease(t.Context(), r, lock.Owner{PID: i + 1}, evict)
				if err != nil {
					assert.ErrorIs(t, err, lock.ErrLocked)
					return
				}
				count.Add(1)
				got.Store(&held)
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, count.Load())
		return *got.Load()
	}
	for range 15 {
		killed := together("").(*lease)
		_, held, err := leaseHolder(t.Context(), commands[0])
		require.NoError(t, err)
		assert.True(t, held)
		killed.end()
		<-killed.ended
		// As with an expired lock, all find the same version to replace.
		require.NoError(t, together(killed.content.Token).Release(t.Context()))
		_, held, err = leaseHolder(t.Context(), commands[0])
		require.NoError(t, err)
		assert.False(t, held)
	}
}

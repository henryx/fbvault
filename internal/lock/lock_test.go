package lock

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.lock")
	check := func(want bool) {
		t.Helper()
		held, err := Held(path)
		require.NoError(t, err)
		assert.Equal(t, want, held)
	}
	check(false)
	l, err := Acquire(path)
	require.NoError(t, err)
	check(true)
	require.NoError(t, l.Release())
	check(false)
}

func TestLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lock")
	first, err := Acquire(filepath.Join(dir, "fb01.lock"))
	require.NoError(t, err)

	_, err = Acquire(filepath.Join(dir, "fb01.lock"))
	require.ErrorIs(t, err, ErrLocked)

	other, err := Acquire(filepath.Join(dir, "fb02.lock"))
	require.NoError(t, err)
	require.NoError(t, other.Release())

	require.NoError(t, first.Release())
	again, err := Acquire(filepath.Join(dir, "fb01.lock"))
	require.NoError(t, err)
	assert.NoError(t, again.Release())
}

func TestLockFolderIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fb01.lock")
	l, err := Acquire(file)
	require.NoError(t, err)
	require.NoError(t, l.Release())

	_, err = Acquire(filepath.Join(file, "fb01.lock"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrLocked)
}

func TestOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.lock")
	owner, err := OwnerOf(path)
	require.NoError(t, err)
	assert.Zero(t, owner)
	for _, want := range []Owner{{Command: "stanza-create", Host: "a-long-host", PID: 123456}, {Command: "backup", Host: "b", PID: 1}} {
		held, err := Acquire(path)
		require.NoError(t, err)
		require.NoError(t, held.SetOwner(want))
		owner, err = OwnerOf(path)
		require.NoError(t, err)
		assert.Equal(t, want, owner)
		open, err := HasOpen(os.Getpid(), path)
		require.NoError(t, err)
		assert.True(t, open)
		require.NoError(t, held.Release())
		owner, err = OwnerOf(path)
		require.NoError(t, err)
		assert.Zero(t, owner, "nobody has it")
		open, err = HasOpen(os.Getpid(), path)
		require.NoError(t, err)
		assert.False(t, open)
	}
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	owner, err = OwnerOf(path)
	require.NoError(t, err)
	assert.Zero(t, owner, "it is being written")
}

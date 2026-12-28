package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobs(t *testing.T) {
	r := New(t.TempDir())
	jobs, err := r.Jobs("fb01")
	require.NoError(t, err)
	assert.Empty(t, jobs)

	j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
	require.NoError(t, err)
	require.NoError(t, j.Step("copying"))
	jobs, err = r.Jobs("fb01")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, Running, jobs[0].State)
	assert.Equal(t, "copying", jobs[0].Message)
	assert.Equal(t, os.Getpid(), jobs[0].PID)
	assert.Nil(t, jobs[0].Ended)

	requested, err := j.CancelRequested()
	require.NoError(t, err)
	assert.False(t, requested)
	require.NoError(t, r.RequestCancel("fb01", jobs[0]))
	requested, err = j.CancelRequested()
	require.NoError(t, err)
	assert.True(t, requested)

	j.SetBackup("ID")
	require.NoError(t, j.Finish(Completed, "ID"))
	first := jobs[0]
	jobs, err = r.Jobs("fb01")
	require.NoError(t, err)
	assert.Equal(t, Completed, jobs[0].State)
	assert.Equal(t, "ID", *jobs[0].Backup)
	assert.WithinDuration(t, time.Now(), *jobs[0].Ended, time.Minute)
	assert.True(t, first.Same(jobs[0]))

	// The request was for the first job.
	j, err = r.StartJob(t.Context(), "fb01", "restore", "Sales")
	require.NoError(t, err)
	requested, err = j.CancelRequested()
	require.NoError(t, err)
	assert.False(t, requested)

	// As when the process dies: the lock goes, the record stays.
	require.NoError(t, j.lock.Release())
	jobs, err = r.Jobs("fb01")
	require.NoError(t, err)
	assert.Equal(t, []string{Interrupted, Completed}, []string{jobs[0].State, jobs[1].State})
	j, err = r.StartJob(t.Context(), "fb01", "restore", "Sales")
	require.NoError(t, err)
	jobs, err = r.Jobs("fb01")
	require.NoError(t, err)
	assert.Equal(t, []string{Running, Interrupted, Completed}, []string{jobs[0].State, jobs[1].State, jobs[2].State})
	require.NoError(t, j.Finish(Failed, "error"))
}

func TestJobsKept(t *testing.T) {
	r := New(t.TempDir())
	for i := range keptJobs + 5 {
		j, err := r.StartJob(t.Context(), "fb01", "backup", fmt.Sprint(i))
		require.NoError(t, err)
		require.NoError(t, j.Finish(Completed, ""))
	}
	jobs, err := r.Jobs("fb01")
	require.NoError(t, err)
	require.Len(t, jobs, keptJobs)
	assert.Equal(t, fmt.Sprint(keptJobs+4), jobs[0].Database)
	entries, err := os.ReadDir(filepath.Join(r.path, "job", "fb01"))
	require.NoError(t, err)
	assert.Len(t, entries, keptJobs+1, "the jobs and the lock")
}

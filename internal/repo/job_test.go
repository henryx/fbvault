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
	jobs, err := r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Empty(t, jobs)

	j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
	require.NoError(t, err)
	require.NoError(t, j.Step(t.Context(), "copying"))
	jobs, err = r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, Running, jobs[0].State)
	assert.Equal(t, "copying", jobs[0].Message)
	assert.Equal(t, os.Getpid(), jobs[0].PID)
	assert.Nil(t, jobs[0].Ended)

	requested, err := j.CancelRequested(t.Context())
	require.NoError(t, err)
	assert.False(t, requested)
	require.NoError(t, r.RequestCancel(t.Context(), "fb01", jobs[0]))
	requested, err = j.CancelRequested(t.Context())
	require.NoError(t, err)
	assert.True(t, requested)

	j.SetBackup("ID")
	require.NoError(t, j.Finish(t.Context(), Completed, "ID"))
	first := jobs[0]
	jobs, err = r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Equal(t, Completed, jobs[0].State)
	assert.Equal(t, "ID", *jobs[0].Backup)
	assert.WithinDuration(t, time.Now(), *jobs[0].Ended, time.Minute)
	assert.True(t, first.Same(jobs[0]))

	// The request was for the first job.
	j, err = r.StartJob(t.Context(), "fb01", "restore", "Sales")
	require.NoError(t, err)
	requested, err = j.CancelRequested(t.Context())
	require.NoError(t, err)
	assert.False(t, requested)

	// As when the process dies: the lock goes, the record stays.
	require.NoError(t, j.lock.Release(t.Context()))
	jobs, err = r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Equal(t, []string{Interrupted, Completed}, []string{jobs[0].State, jobs[1].State})
	j, err = r.StartJob(t.Context(), "fb01", "restore", "Sales")
	require.NoError(t, err)
	jobs, err = r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Equal(t, []string{Running, Interrupted, Completed}, []string{jobs[0].State, jobs[1].State, jobs[2].State})
	require.NoError(t, j.Finish(t.Context(), Failed, "error"))
}

func TestJobsKept(t *testing.T) {
	r := New(t.TempDir())
	for i := range keptJobs + 5 {
		j, err := r.StartJob(t.Context(), "fb01", "backup", fmt.Sprint(i))
		require.NoError(t, err)
		require.NoError(t, j.Finish(t.Context(), Completed, ""))
	}
	jobs, err := r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	require.Len(t, jobs, keptJobs)
	assert.Equal(t, fmt.Sprint(keptJobs+4), jobs[0].Database)
	entries, err := os.ReadDir(filepath.Join(r.store.location(""), "job", "fb01"))
	require.NoError(t, err)
	assert.Len(t, entries, keptJobs+1, "the jobs and the lock")
}

// inFuture renames the record of a job as if the clock had been ahead.
func inFuture(t *testing.T, r *Repo, j *RunningJob, i int) {
	t.Helper()
	name := time.Now().AddDate(1, 0, i).UTC().Format(jobTimeFormat)
	require.NoError(t, os.Rename(filepath.Join(r.store.location(j.folder), j.name+jobExtension), filepath.Join(r.store.location(j.folder), name+jobExtension)))
}

func TestJobsAfterFutureOnes(t *testing.T) {
	r := New(t.TempDir())
	for i := range keptJobs {
		j, err := r.StartJob(t.Context(), "fb01", "backup", "Future")
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, j.lock.Release(t.Context())) // it was killed
		} else {
			require.NoError(t, j.Finish(t.Context(), Completed, ""))
		}
		inFuture(t, r, j, i)
	}
	for range 2 {
		j, err := r.StartJob(t.Context(), "fb01", "backup", "Now")
		require.NoError(t, err)
		jobs, err := r.Jobs(t.Context(), "fb01")
		require.NoError(t, err)
		require.Len(t, jobs, keptJobs)
		assert.Equal(t, "Now", jobs[keptJobs-1].Database, "its record is kept")
		for i, job := range jobs {
			assert.Equal(t, i == keptJobs-1, job.State == Running, i)
		}
		require.NoError(t, j.Finish(t.Context(), Completed, ""))
	}
}

// A version that doesn't record which job is running has the lock.
func TestJobsOfOldVersion(t *testing.T) {
	r := New(t.TempDir())
	j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
	require.NoError(t, err)
	require.NoError(t, os.Truncate(filepath.Join(r.store.location(j.folder), runningLock), 0))
	jobs, err := r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Equal(t, Running, jobs[0].State)
	require.NoError(t, j.Finish(t.Context(), Completed, ""))
}

// None of these jobs is interrupted, whenever Jobs looks.
func TestJobsWhileTheyChange(t *testing.T) {
	r := New(t.TempDir())
	done := make(chan error, 1)
	// It ends after its jobs; the loop below waits for it.
	go func() {
		for range 60 {
			j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
			if err == nil {
				err = j.Finish(t.Context(), Completed, "")
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		select {
		case err := <-done:
			require.NoError(t, err)
			return
		default:
		}
		jobs, err := r.Jobs(t.Context(), "fb01")
		require.NoError(t, err)
		for _, j := range jobs {
			assert.NotEqual(t, Interrupted, j.State)
		}
	}
}

func TestRefresh(t *testing.T) {
	ctx := t.Context()
	r := New(t.TempDir())
	start := func() (*RunningJob, Job) {
		j, err := r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		jobs, err := r.Jobs(ctx, "fb01")
		require.NoError(t, err)
		return j, jobs[0]
	}
	state := func(j Job) string {
		now, err := r.Refresh(ctx, "fb01", j)
		require.NoError(t, err)
		assert.True(t, now.Same(j))
		return now.State
	}
	j, first := start()
	require.NoError(t, j.Step(ctx, "copying"))
	now, err := r.Refresh(ctx, "fb01", first)
	require.NoError(t, err)
	assert.Equal(t, []string{Running, "copying"}, []string{now.State, now.Message})
	// As a version that doesn't record which job is running.
	lockFile := filepath.Join(r.store.location(j.folder), runningLock)
	require.NoError(t, os.Truncate(lockFile, 0))
	assert.Equal(t, Running, state(first))
	require.NoError(t, j.Finish(ctx, Cancelled, "copying"))
	assert.Equal(t, Cancelled, state(first))

	killed, second := start()
	require.NoError(t, killed.lock.Release(ctx))
	assert.Equal(t, Interrupted, state(second))
	next, _ := start()
	assert.Equal(t, Interrupted, state(second), "the lock is of the next one")
	assert.Equal(t, Cancelled, state(first))

	path := filepath.Join(r.store.location(next.folder), killed.name+jobExtension)
	require.NoError(t, os.Truncate(path, 0))
	_, err = r.Refresh(ctx, "fb01", second)
	require.Len(t, DamagedIn(err), 1)
	assert.Equal(t, path, DamagedIn(err)[0].Path)
	require.NoError(t, os.Remove(path))
	_, err = r.Refresh(ctx, "fb01", second)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, next.Finish(ctx, Completed, ""))
}

// None of these jobs is interrupted, whenever Refresh looks.
func TestRefreshWhileItEnds(t *testing.T) {
	r := New(t.TempDir())
	for range 30 {
		j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
		require.NoError(t, err)
		ended := make(chan error, 1)
		// It ends at once; the test waits for it below.
		go func() { ended <- j.Finish(t.Context(), Completed, "") }()
		for now := (Job{State: Running, name: j.name}); now.State != Completed; {
			now, err = r.Refresh(t.Context(), "fb01", now)
			require.NoError(t, err)
			require.NotEqual(t, Interrupted, now.State)
		}
		require.NoError(t, <-ended)
	}
}

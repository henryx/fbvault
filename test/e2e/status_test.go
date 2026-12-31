//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// jobStatus is an element of the JSON output of status.
type jobStatus struct {
	Command, Database, State, Message, Host string
	Started                                 time.Time
	Ended                                   *time.Time
	Backup                                  *string
	PID                                     int
}

func parseStatus(t *testing.T, r result) []jobStatus {
	t.Helper()
	require.Equal(t, 0, r.code, r.stderr)
	var jobs []jobStatus
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &jobs))
	return jobs
}

func states(jobs []jobStatus) []string {
	list := []string{}
	for _, j := range jobs {
		list = append(list, j.State)
	}
	return list
}

// The backups connect to a server that never answers.
func TestStatusAndCancel(t *testing.T) {
	t.Parallel()
	repo, spool := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "backup", "fb01"), 0o750))
	args := []string{"-P", spool, "-R", repo}
	run := func(command ...string) result {
		t.Helper()
		return fbvault(t, append(append([]string{"-N", "fb01", "-D", "u@h"}, args...), command...)...)
	}
	status := func() []jobStatus {
		t.Helper()
		return parseStatus(t, run("status", "-o", "json"))
	}
	backup := append(args[:len(args):len(args)], "backup", "--db", "Sales")

	assert.Empty(t, status())
	assert.Equal(t, [][]string{{"STARTED", "COMMAND", "DATABASE", "STATE", "DURATION", "MESSAGE"}}, table(run("status").stdout))
	r := run("cancel")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "running")

	cmd := startHanging(t, backup)
	jobs := status()
	require.Len(t, jobs, 1)
	assert.Equal(t, "running", jobs[0].State)
	assert.Equal(t, "backup", jobs[0].Command)
	assert.Equal(t, "Sales", jobs[0].Database)
	assert.Equal(t, cmd.Process.Pid, jobs[0].PID)
	assert.WithinDuration(t, time.Now(), jobs[0].Started, time.Minute)
	assert.Nil(t, jobs[0].Ended)
	assert.Nil(t, jobs[0].Backup)
	assert.NotEmpty(t, jobs[0].Message)
	assert.Contains(t, run("status").stdout, "running")

	r = run("cancel")
	assert.Equal(t, 0, r.code, r.stderr)
	assert.Empty(t, r.stdout)
	_ = cmd.Wait() // the exit code is checked below
	assert.Equal(t, 1, cmd.ProcessState.ExitCode())
	jobs = status()
	assert.Equal(t, []string{"cancelled"}, states(jobs))
	assert.NotNil(t, jobs[0].Ended)
	assert.Equal(t, 1, run("cancel").code, "it isn't running any more")

	// The old request doesn't cancel a new job.
	cmd = startHanging(t, backup)
	time.Sleep(1500 * time.Millisecond)
	assert.Equal(t, []string{"running", "cancelled"}, states(status()))
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	_ = cmd.Wait()
	assert.Equal(t, []string{"cancelled", "cancelled"}, states(status()))

	cmd = startHanging(t, backup)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	jobs = status()
	assert.Equal(t, []string{"interrupted", "cancelled", "cancelled"}, states(jobs))
	assert.Nil(t, jobs[0].Ended)
	assert.Equal(t, 1, run("cancel").code)

	left, err := os.ReadDir(spool)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestStatusOfJobs(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		env := settings(fb, "status01", t.TempDir())
		createDatabase(t, fb, "Status")
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		require.Equal(t, 0, fbvaultEnv(t, env, "backup", "--db", "Status").code)
		require.Equal(t, 1, fbvaultEnv(t, env, "backup", "--db", "NoSuchDatabase").code)
		require.Equal(t, 0, fbvaultEnv(t, env, "restore", "--db", "Status", "--target", "/var/lib/firebird/data/status-restored.fdb").code)

		jobs := parseStatus(t, fbvaultEnv(t, env, "status", "-o", "json", "--sql-dsn", "u@"+closedAddress(t)))
		require.Equal(t, []string{"completed", "failed", "completed"}, states(jobs))
		assert.Equal(t, "restore", jobs[0].Command)
		require.NotNil(t, jobs[2].Backup)
		assert.Regexp(t, fullID, *jobs[2].Backup)
		assert.Equal(t, *jobs[2].Backup, jobs[2].Message)
		assert.Equal(t, jobs[2].Backup, jobs[0].Backup)
		assert.Nil(t, jobs[1].Backup)
		assert.Contains(t, jobs[1].Message, "NoSuchDatabase")
		for _, j := range jobs {
			assert.NotNil(t, j.Ended)
			assert.NotEmpty(t, j.Host)
			assert.NotContains(t, j.Message, fb.Password)
		}
		assert.Len(t, table(fbvaultEnv(t, env, "status").stdout), 4)
	})
}

// A job ran, and was killed, while the clock was ahead: its record stays the
// newest.
func TestStatusAndCancelAfterFutureJob(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "backup", "fb01"), 0o750))
	args := []string{"-P", t.TempDir(), "-R", repo}
	run := func(command string, more ...string) result {
		t.Helper()
		return fbvault(t, append(append([]string{"-N", "fb01", "-D", "u@h"}, args...), append([]string{command}, more...)...)...)
	}
	backup := append(args[:len(args):len(args)], "backup", "--db", "Sales")
	cmd := startHanging(t, backup)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	records, err := filepath.Glob(filepath.Join(repo, "job", "fb01", "*.json"))
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.NoError(t, os.Rename(records[0], filepath.Join(filepath.Dir(records[0]), "2999"+filepath.Base(records[0])[4:])))

	cmd = startHanging(t, backup)
	assert.Equal(t, []string{"interrupted", "running"}, states(parseStatus(t, run("status", "-o", "json"))))
	r := run("cancel")
	assert.Equal(t, 0, r.code, r.stderr)
	if r.code == 0 {
		_ = cmd.Wait()
	}
	assert.Equal(t, []string{"interrupted", "cancelled"}, states(parseStatus(t, run("status", "-o", "json"))))
	assert.Equal(t, 1, run("cancel").code, "it isn't running any more")
}

package repo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fbvault/internal/lock"
	"fbvault/internal/storage"
)

// The states of a job.
const (
	Running     = "running"
	Completed   = "completed"
	Failed      = "failed"
	Cancelled   = "cancelled"
	Interrupted = "interrupted" // its process died
)

const (
	keptJobs      = 20
	jobExtension  = ".json"
	jobTimeFormat = "20060102-150405.000000000" // sorts by time
	runningLock   = "running.lock"
	cancelFile    = "cancel" // has the name of the job to cancel
)

// Job describes a backup or a restore that ran or is running on a stanza.
type Job struct {
	Command  string     `json:"command"`
	Database string     `json:"database"`
	State    string     `json:"state"`
	Started  time.Time  `json:"started"`
	Ended    *time.Time `json:"ended"`   // nil if it is running or was interrupted
	Message  string     `json:"message"` // what it does or did, the error, or the ID of the backup
	Backup   *string    `json:"backup"`  // the ID of the backup made or restored
	Host     string     `json:"host"`
	PID      int        `json:"pid"`

	name string // of its file, without the extension
}

// RunningJob is the job of this process. It holds a lock, by which others know
// that it is running. Its methods are not safe for concurrent use, but for
// CancelRequested.
type RunningJob struct {
	folder string
	name   string // as in job
	job    Job
	lock   *lock.Lock
}

func (r *Repo) jobFolder(stanza string) string {
	return filepath.Join(r.path, "job", stanza)
}

// StartJob records that a job starts, and forgets the oldest ones. The caller
// must have the lock of the stanza, and call Finish at the end.
func (r *Repo) StartJob(ctx context.Context, stanza, command, database string) (_ *RunningJob, err error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("record the job: %w", err)
	}
	now := time.Now().UTC()
	name := now.Format(jobTimeFormat)
	j := &RunningJob{
		folder: r.jobFolder(stanza),
		name:   name,
		job: Job{
			Command: command, Database: database, State: Running, Started: now.Truncate(time.Second),
			Message: "starting", Host: host, PID: os.Getpid(),
		},
	}
	if j.lock, err = acquireRunning(ctx, filepath.Join(j.folder, runningLock)); err != nil {
		return nil, fmt.Errorf("record the job: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, j.lock.Release())
		}
	}()
	// Before the record: who finds that then knows that it is running.
	if err := j.lock.SetOwner(lock.Owner{Command: command, Host: host, PID: j.job.PID, Job: name}); err != nil {
		return nil, fmt.Errorf("record the job: %w", err)
	}
	if err := j.write(ctx); err != nil {
		return nil, err
	}
	if err := pruneJobs(j.folder, name); err != nil {
		return nil, err
	}
	return j, nil
}

// acquireRunning acquires the lock of the running job. No other job can have
// it, but Jobs may, for a moment.
func acquireRunning(ctx context.Context, path string) (*lock.Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		held, err := lock.Acquire(path)
		if !errors.Is(err, lock.ErrLocked) {
			return held, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Step records what the job is doing.
func (j *RunningJob) Step(ctx context.Context, message string) error {
	j.job.Message = message
	return j.write(ctx)
}

// SetBackup records the ID of the backup that the job makes or restores.
func (j *RunningJob) SetBackup(id string) { j.job.Backup = &id }

// Message returns what the job is doing.
func (j *RunningJob) Message() string { return j.job.Message }

// Finish records how the job ended, also if ctx is done.
func (j *RunningJob) Finish(ctx context.Context, state, message string) error {
	now := time.Now().UTC().Truncate(time.Second)
	j.job.State, j.job.Message, j.job.Ended = state, message, &now
	err := j.write(context.WithoutCancel(ctx))
	// After the record: who finds the lock free then finds how the job ended.
	return errors.Join(err, j.lock.Release())
}

// CancelRequested tells whether RequestCancel asked to cancel the job.
func (j *RunningJob) CancelRequested(ctx context.Context) (bool, error) {
	data, err := os.ReadFile(filepath.Join(j.folder, cancelFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the request to cancel: %w", err)
	}
	return string(data) == j.name, nil
}

func (j *RunningJob) write(ctx context.Context) error {
	data, err := json.MarshalIndent(j.job, "", "  ")
	if err != nil {
		return fmt.Errorf("record the job: %w", err)
	}
	if err := replaceFile(filepath.Join(j.folder, j.name+jobExtension), append(data, '\n')); err != nil {
		return fmt.Errorf("record the job: %w", err)
	}
	return nil
}

// replaceFile writes a file so that a reader finds the old content or the new
// one, never a part, also after a crash of the system.
func replaceFile(path string, data []byte) error {
	temporary := filepath.Join(filepath.Dir(path), "."+filepath.Base(path))
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640) //nolint:gosec // in the repository
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return storage.SyncFolder(filepath.Dir(path))
}

// jobNames returns the names of the jobs in a folder, the oldest first.
func jobNames(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the jobs: %w", err)
	}
	var names []string
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), jobExtension)
		if ok && !strings.HasPrefix(name, ".") {
			names = append(names, name)
		}
	}
	return names, nil
}

// pruneJobs deletes the oldest records, but not that of the job called running:
// if the clock was ahead once, it may not be the newest.
func pruneJobs(folder, running string) error {
	names, err := jobNames(folder)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == running })
	for i := range len(names) - (keptJobs - 1) {
		if err := os.Remove(filepath.Join(folder, names[i]+jobExtension)); err != nil {
			return fmt.Errorf("forget an old job: %w", err)
		}
	}
	return nil
}

// Jobs returns the last jobs of a stanza, the newest first. It takes no lock of
// the stanza. If the records of some are damaged, it returns the others with a
// DamagedError.
func (r *Repo) Jobs(ctx context.Context, stanza string) ([]Job, error) {
	folder := r.jobFolder(stanza)
	path := filepath.Join(folder, runningLock)
	for {
		before, err := lock.OwnerOf(path)
		if err != nil {
			return nil, err
		}
		jobs, newest, err := readJobs(folder)
		if (err != nil && DamagedIn(err) == nil) || !slices.ContainsFunc(jobs, isRunning) {
			return jobs, err
		}
		held, lockErr := lock.Held(path)
		if lockErr != nil {
			return nil, lockErr
		}
		after, lockErr := lock.OwnerOf(path)
		if lockErr != nil {
			return nil, lockErr
		}
		if after != before {
			continue // a job started or ended meanwhile, so the records may be old
		}
		if !held {
			// The job may have both started and ended meanwhile: then its record now
			// says how.
			again, _, err := readJobs(folder)
			if err != nil && DamagedIn(err) == nil {
				return nil, err
			}
			if !slices.EqualFunc(jobs, again, func(a, b Job) bool { return a.Same(b) && a.State == b.State }) {
				continue
			}
		}
		running := after.Job
		if running == "" {
			running = newest // FBVault 0.4 doesn't record it
		}
		for i := range jobs {
			// The record of the running one may be damaged, and so not here.
			if isRunning(jobs[i]) && (jobs[i].name != running || !held) {
				jobs[i].State = Interrupted
			}
		}
		return jobs, err
	}
}

func isRunning(j Job) bool { return j.State == Running }

// readJobs returns the jobs in a folder, the newest first, and the name of the
// newest record, damaged or not. If some are damaged, it returns the others
// with a DamagedError.
func readJobs(folder string) (jobs []Job, newest string, err error) {
	names, err := jobNames(folder)
	if err != nil {
		return nil, "", err
	}
	if len(names) > 0 {
		newest = names[len(names)-1]
	}
	var damaged []Damaged
	for _, name := range names {
		path := filepath.Join(folder, name+jobExtension)
		data, err := os.ReadFile(path) //nolint:gosec // in the repository
		if errors.Is(err, fs.ErrNotExist) {
			continue // a job that started since then forgot it
		}
		if err != nil {
			return nil, "", fmt.Errorf("read a job: %w", err)
		}
		j := Job{name: name}
		if err := json.Unmarshal(data, &j); err != nil {
			damaged = append(damaged, Damaged{Path: path, Err: err})
			continue
		}
		jobs = append(jobs, j)
	}
	slices.SortFunc(jobs, func(a, b Job) int { return cmp.Compare(b.name, a.name) })
	return jobs, newest, damagedError(damaged)
}

// Same tells whether two values, of different calls of Jobs, are of one job.
func (j Job) Same(other Job) bool { return j.name == other.name }

// RequestCancel asks the process of a running job to cancel it.
func (r *Repo) RequestCancel(ctx context.Context, stanza string, j Job) error {
	if err := replaceFile(filepath.Join(r.jobFolder(stanza), cancelFile), []byte(j.name)); err != nil {
		return fmt.Errorf("ask to cancel the job: %w", err)
	}
	return nil
}

package repo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"fbvault/internal/lock"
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
	finishLimit   = 30 * time.Second // for the record of the end of a job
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
	store  store
	folder string
	name   string // as in job
	job    Job
	lock   Lock
}

func jobFolder(stanza string) string { return path.Join("job", stanza) }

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
		store:  r.store,
		folder: jobFolder(stanza),
		name:   name,
		job: Job{
			Command: command, Database: database, State: Running, Started: now.Truncate(time.Second),
			Message: "starting", Host: host, PID: os.Getpid(),
		},
	}
	// Before the record: who finds that then knows that it is running.
	owner := lock.Owner{Command: command, Host: host, PID: j.job.PID, Job: name}
	if j.lock, err = r.store.acquireRunning(ctx, path.Join(j.folder, runningLock), owner); err != nil {
		return nil, fmt.Errorf("record the job: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, j.lock.Release(ctx))
		}
	}()
	if err := j.write(ctx); err != nil {
		return nil, err
	}
	if err := r.pruneJobs(ctx, j.folder, name); err != nil {
		return nil, err
	}
	return j, nil
}

// ForgetRunning lets Jobs know that the running job, if there is one, was
// killed. The caller must have the lock of the stanza.
func (r *Repo) ForgetRunning(ctx context.Context, stanza string) error {
	if err := r.store.forgetRunning(ctx, path.Join(jobFolder(stanza), runningLock)); err != nil {
		return fmt.Errorf("forget the job that was running: %w", err)
	}
	return nil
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishLimit)
	defer cancel()
	err := j.write(ctx)
	// After the record: who finds the lock free then finds how the job ended.
	return errors.Join(err, j.lock.Release(ctx))
}

// CancelRequested tells whether RequestCancel asked to cancel the job.
func (j *RunningJob) CancelRequested(ctx context.Context) (bool, error) {
	data, err := j.store.read(ctx, path.Join(j.folder, cancelFile))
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
	if err := j.store.replace(ctx, path.Join(j.folder, j.name+jobExtension), append(data, '\n')); err != nil {
		return fmt.Errorf("record the job: %w", err)
	}
	return nil
}

// jobNames returns the names of the jobs in a folder, the oldest first.
func (r *Repo) jobNames(ctx context.Context, folder string) ([]string, error) {
	files, _, err := r.store.list(ctx, folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the jobs: %w", err)
	}
	var names []string
	for _, file := range files {
		name, ok := strings.CutSuffix(file, jobExtension)
		if ok && !strings.HasPrefix(name, ".") {
			names = append(names, name)
		}
	}
	return names, nil
}

// pruneJobs deletes the oldest records, but not that of the job called running:
// if the clock was ahead once, it may not be the newest.
func (r *Repo) pruneJobs(ctx context.Context, folder, running string) error {
	names, err := r.jobNames(ctx, folder)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == running })
	for i := range len(names) - (keptJobs - 1) {
		if err := r.store.remove(ctx, path.Join(folder, names[i]+jobExtension)); err != nil {
			return fmt.Errorf("forget an old job: %w", err)
		}
	}
	return nil
}

// Jobs returns the last jobs of a stanza, the newest first. It takes no lock of
// the stanza. If the records of some are damaged, it returns the others with a
// DamagedError.
func (r *Repo) Jobs(ctx context.Context, stanza string) ([]Job, error) {
	folder := jobFolder(stanza)
	running := path.Join(folder, runningLock)
	ended := make(map[string]Job)
	jobs, _, err := r.readJobs(ctx, folder, ended)
	for {
		if (err != nil && DamagedIn(err) == nil) || !slices.ContainsFunc(jobs, isRunning) {
			return jobs, err
		}
		owner, held, lockErr := r.store.holder(ctx, running)
		if lockErr != nil {
			return nil, fmt.Errorf("find the running job: %w", lockErr)
		}
		// If a job started or ended meanwhile, the records were old.
		again, newest, againErr := r.readJobs(ctx, folder, ended)
		same := slices.EqualFunc(jobs, again, func(a, b Job) bool { return a.Same(b) && a.State == b.State })
		jobs, err = again, againErr
		if !same {
			continue
		}
		if err != nil && DamagedIn(err) == nil {
			return nil, err
		}
		name := owner.Job
		if name == "" {
			name = newest // FBVault 0.4 doesn't record it
		}
		for i := range jobs {
			// The record of the running one may be damaged, and so not here.
			if isRunning(jobs[i]) && (jobs[i].name != name || !held) {
				jobs[i].State = Interrupted
			}
		}
		return jobs, err
	}
}

// Refresh returns a job, of an earlier call of Jobs, as it is now. It reads much
// less than Jobs. If the record is damaged, the error is a DamagedError.
func (r *Repo) Refresh(ctx context.Context, stanza string, j Job) (Job, error) {
	folder := jobFolder(stanza)
	now, err := r.readJob(ctx, folder, j.name)
	if err != nil || !isRunning(now) {
		return now, err
	}
	owner, held, err := r.store.holder(ctx, path.Join(folder, runningLock))
	if err != nil {
		return Job{}, fmt.Errorf("find the running job: %w", err)
	}
	// Without a name, the lock is of FBVault 0.4, or was taken just now.
	if held && (owner.Job == j.name || owner.Job == "") {
		return now, nil
	}
	// If it ended meanwhile, the record was old.
	if now, err = r.readJob(ctx, folder, j.name); err == nil && isRunning(now) {
		now.State = Interrupted
	}
	return now, err
}

func (r *Repo) readJob(ctx context.Context, folder, name string) (Job, error) {
	file := path.Join(folder, name+jobExtension)
	data, err := r.store.read(ctx, file)
	if err != nil {
		return Job{}, fmt.Errorf("read a job: %w", err)
	}
	j := Job{name: name}
	if err := json.Unmarshal(data, &j); err != nil {
		return Job{}, damagedError([]Damaged{{Path: r.store.location(file), Err: err}})
	}
	return j, nil
}

func isRunning(j Job) bool { return j.State == Running }

// readJobs returns the jobs in a folder, the newest first, and the name of the
// newest record, damaged or not. If some are damaged, it returns the others
// with a DamagedError. ended has the jobs that it need not read, by name, and it
// adds those that have ended: their records don't change any more.
func (r *Repo) readJobs(ctx context.Context, folder string, ended map[string]Job) (jobs []Job, newest string, err error) {
	names, err := r.jobNames(ctx, folder)
	if err != nil {
		return nil, "", err
	}
	if len(names) > 0 {
		newest = names[len(names)-1]
	}
	var unknown, files []string
	for _, name := range names {
		if j, ok := ended[name]; ok {
			jobs = append(jobs, j)
			continue
		}
		unknown = append(unknown, name)
		files = append(files, path.Join(folder, name+jobExtension))
	}
	var damaged []Damaged
	for i, c := range readTogether(ctx, r.store, files) {
		if errors.Is(c.err, fs.ErrNotExist) {
			continue // a job that started since then forgot it
		}
		if c.err != nil {
			return nil, "", fmt.Errorf("read a job: %w", c.err)
		}
		j := Job{name: unknown[i]}
		if err := json.Unmarshal(c.data, &j); err != nil {
			damaged = append(damaged, Damaged{Path: r.store.location(files[i]), Err: err})
			continue
		}
		if !isRunning(j) {
			ended[j.name] = j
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
	if err := r.store.replace(ctx, path.Join(jobFolder(stanza), cancelFile), []byte(j.name)); err != nil {
		return fmt.Errorf("ask to cancel the job: %w", err)
	}
	return nil
}

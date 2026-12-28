package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/crawler"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/sitelock"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

type JobStatus string

const (
	JobStatusPending   JobStatus = "pending"
	JobStatusRunning   JobStatus = "running"
	JobStatusCompleted JobStatus = "completed"
	JobStatusFailed    JobStatus = "failed"
	JobStatusCancelled JobStatus = "cancelled"
)

const (
	jobsDirName          = "mcp_jobs"
	legacyJobsFilename   = "mcp_jobs.json"    // one file for every server; imported, never written
	legacyMarker         = ".legacy-imported" // in mcp_jobs/: the legacy file has been imported
	jobsFileVersion      = 1
	flushInterval        = 2 * time.Second
	restartFailedMsg     = "MCP server restarted during crawl"
	shutdownCancelledMsg = "MCP server shut down during crawl"
	// maxTerminalJobs bounds retained finished jobs so a long-lived server does
	// not grow m.jobs (and the persisted file) without limit. Active jobs are
	// never pruned.
	maxTerminalJobs = 100
)

// lockFile and writeFile are swapped by tests.
var (
	lockFile  = sitelock.TryLockFile
	writeFile = utils.WriteFileAtomic
)

func isTerminalStatus(s JobStatus) bool {
	return s == JobStatusCompleted || s == JobStatusFailed || s == JobStatusCancelled
}

type Job struct {
	ID      string    `json:"id"`
	SiteKey string    `json:"site_key"`
	Status  JobStatus `json:"status"`
	// Seq is a per-manager creation counter. StartedAt alone cannot order jobs
	// on a platform whose clock is too coarse to separate two CreateJob calls
	// (Windows), and job IDs are random UUIDs, so it takes a monotonic key to
	// keep "newest first" meaning what it says.
	Seq                 uint64                 `json:"seq"`
	StartedAt           time.Time              `json:"started_at"`
	CompletedAt         time.Time              `json:"completed_at,omitempty"`
	PagesProcessed      int64                  `json:"pages_processed"`
	PagesQueued         int64                  `json:"pages_queued"`
	PagesUnchanged      int64                  `json:"pages_unchanged"` // incremental re-checks that matched; not in PagesProcessed
	PagesSaved          int64                  `json:"pages_saved"`
	PagesFailed         int64                  `json:"pages_failed"`
	PagesCarriedForward int64                  `json:"pages_carried_forward"`
	Failures            []crawler.FailureClass `json:"failures,omitempty"`
	Refused             string                 `json:"refused,omitempty"`
	ErrorMessage        string                 `json:"error_message,omitempty"`
	Incremental         bool                   `json:"incremental"`

	ctx    context.Context
	cancel context.CancelFunc
	// progress reads the running crawler's counters; nil once the crawl ends.
	progress func() JobProgress
}

// JobProgress is a point-in-time read of a crawl's counters.
type JobProgress struct {
	Processed      int64
	Queued         int64
	Unchanged      int64
	Saved          int64
	Failed         int64
	CarriedForward int64
	Failures       []crawler.FailureClass
}

// siteWorker holds a site's crawl slot. job is nil while a config save
// holds the slot through ReserveSite, and while StartJob takes the site lock.
type siteWorker struct {
	job     *Job
	done    chan struct{}
	release func() // the job's site lock; nil for a ReserveSite hold
}

type jobsFile struct {
	Version int    `json:"version"`
	Jobs    []*Job `json:"jobs"`
}

type JobManager struct {
	jobs   map[string]*Job
	mu     sync.RWMutex
	bysite map[string]string // siteKey -> jobID for running jobs
	// workers holds each site whose crawl goroutine has not returned yet. It
	// outlives bysite after a cancel, while the crawl unwinds with the site's
	// store still open.
	workers map[string]*siteWorker

	// Each server writes only its own file and holds its lock for its
	// lifetime, so a starting server can tell a live peer from a dead one.
	dir         string // <state_dir>/mcp_jobs; empty disables persistence
	id          string
	persistPath string // <dir>/<id>.json
	serverLock  *sitelock.Lock
	log         *slog.Logger

	seq atomic.Uint64 // monotonic creation counter; see Job.Seq

	flushMu   sync.Mutex // serializes disk writes; never held with mu
	stopOnce  sync.Once
	dirty     atomic.Bool
	stopFlush chan struct{}
	flushDone chan struct{}
}

// NewJobManager returns a JobManager. With an empty stateDir the manager is
// purely in-memory. Otherwise it persists to its own file under
// <stateDir>/mcp_jobs, adopting the jobs of servers that died (in-flight ones
// as failed). State mutations flush immediately while UpdateProgress is
// debounced. Callers must Stop() during shutdown to drain the background
// flusher and release the server lock.
func NewJobManager(stateDir string, log *slog.Logger) *JobManager {
	m := &JobManager{
		jobs:    make(map[string]*Job),
		bysite:  make(map[string]string),
		workers: make(map[string]*siteWorker),
		log:     log,
	}
	if stateDir == "" {
		return m
	}
	m.dir = filepath.Join(stateDir, jobsDirName)
	m.id = uuid.New().String()
	m.persistPath = filepath.Join(m.dir, m.id+".json")
	m.start(stateDir)
	m.stopFlush = make(chan struct{})
	m.flushDone = make(chan struct{})
	go m.flushLoop()
	return m
}

func (m *JobManager) warn(msg string, args ...any) {
	if m.log != nil {
		m.log.Warn(msg, args...)
	}
}

type deadServer struct {
	id   string
	lock *sitelock.Lock
}

// start takes this server's lock and adopts dead servers' jobs. Errors are
// non-fatal: the server still runs and persists what it can.
func (m *JobManager) start(stateDir string) {
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		m.warn("failed to create MCP jobs directory", "path", m.dir, "err", err)
		return
	}
	var dead []deadServer
	switch l, err := lockFile(filepath.Join(m.dir, m.id+".lock")); {
	case err == nil:
		m.serverLock = l
		dead = m.adoptDead()
	case errors.Is(err, sitelock.ErrUnsupported):
		m.warn("file locking is not supported here; other MCP servers' jobs are left alone and earlier jobs are not carried over", "path", m.dir)
	default:
		m.warn("failed to lock this MCP server's jobs file; other servers' jobs are left alone", "path", m.dir, "err", err)
	}
	claimedLegacy := m.importLegacy(stateDir)
	m.pruneTerminalLocked()
	if len(m.jobs) > 0 {
		if err := m.write(); err != nil {
			m.warn("failed to write jobs file", "err", err)
			if claimedLegacy {
				_ = os.Remove(filepath.Join(m.dir, legacyMarker))
			}
			for _, d := range dead {
				_ = d.lock.Unlock()
			}
			return
		}
	}
	// The JSON goes first: a process that locks the lock file before it is
	// removed then finds nothing to adopt.
	for _, d := range dead {
		if err := os.Remove(filepath.Join(m.dir, d.id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.warn("failed to remove adopted jobs file", "server", d.id, "err", err)
			_ = d.lock.Unlock()
			continue
		}
		if err := d.lock.Remove(); err != nil {
			m.warn("failed to remove adopted server lock", "server", d.id, "err", err)
		}
	}
	if m.log != nil && len(m.jobs) > 0 {
		m.log.Info("loaded MCP jobs", "count", len(m.jobs), "path", m.persistPath)
	}
}

// importLegacy imports the old single jobs file once per state_dir: only the
// server that creates the marker imports it, and reports whether it did. The
// file stays for older binaries.
func (m *JobManager) importLegacy(stateDir string) bool {
	legacy := filepath.Join(stateDir, legacyJobsFilename)
	if _, err := os.Stat(legacy); err != nil {
		return false
	}
	marker := filepath.Join(m.dir, legacyMarker)
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if !errors.Is(err, os.ErrExist) {
			m.warn("failed to mark legacy jobs file as imported", "err", err)
		}
		return false
	}
	_ = f.Close()
	if err := m.mergeFile(legacy); err != nil {
		m.warn("failed to read jobs file", "path", legacy, "err", err)
		_ = os.Remove(marker)
		return false
	}
	return true
}

// adoptDead merges the jobs of every server whose lock it can take, and
// returns those locks still held.
func (m *JobManager) adoptDead() []deadServer {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		m.warn("failed to list MCP jobs directory", "path", m.dir, "err", err)
		return nil
	}
	var dead []deadServer
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".lock")
		if !ok || e.IsDir() || id == m.id {
			continue
		}
		l, err := lockFile(filepath.Join(m.dir, e.Name()))
		if err != nil {
			continue // alive (ErrLocked), or unknowable: leave it alone
		}
		if err := m.mergeFile(filepath.Join(m.dir, id+".json")); err != nil {
			m.warn("failed to read jobs file; leaving it for a later server", "server", id, "err", err)
			_ = l.Unlock()
			continue
		}
		dead = append(dead, deadServer{id: id, lock: l})
	}
	return dead
}

// mergeFile adds the jobs in path, reclassifying in-flight ones as failed:
// their server is gone. A job already known by ID keeps the copy in memory. A
// missing or unparsable file adds nothing; only a failed read is an error.
func (m *JobManager) mergeFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var file jobsFile
	if err := json.Unmarshal(data, &file); err != nil {
		m.warn("failed to parse jobs file", "path", path, "err", err)
		return nil
	}
	now := time.Now().UTC()
	// Shared already-cancelled context: adopted jobs are terminal and only need
	// a non-nil ctx for GetContext.
	deadCtx, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	for _, job := range file.Jobs {
		if job == nil || job.ID == "" {
			continue
		}
		if _, ok := m.jobs[job.ID]; ok {
			continue
		}
		if job.Status == JobStatusPending || job.Status == JobStatusRunning {
			job.Status = JobStatusFailed
			job.ErrorMessage = restartFailedMsg
			if job.CompletedAt.IsZero() {
				job.CompletedAt = now
			}
		}
		job.ctx = deadCtx //nolint:fatcontext // shared dead context, see above
		job.cancel = deadCancel
		m.jobs[job.ID] = job
		// Resume numbering above adopted jobs so a new job cannot sort below
		// one already on disk.
		if job.Seq > m.seq.Load() {
			m.seq.Store(job.Seq)
		}
	}
	return nil
}

// viewLocked returns a copy of job with live counters filled in, so readers
// never share memory with the running crawl. Caller must hold m.mu.
func viewLocked(job *Job) *Job {
	view := *job
	view.ctx = nil
	view.cancel = nil
	view.progress = nil
	if job.progress != nil {
		view.applyProgress(job.progress())
	}
	return &view
}

func (j *Job) applyProgress(p JobProgress) {
	j.PagesProcessed = p.Processed
	j.PagesQueued = p.Queued
	j.PagesUnchanged = p.Unchanged
	j.PagesSaved = p.Saved
	j.PagesFailed = p.Failed
	j.PagesCarriedForward = p.CarriedForward
	j.Failures = p.Failures
}

// snapshotLocked returns a deep copy of the jobs for serialization. Caller
// must hold m.mu.
func (m *JobManager) snapshotLocked() []*Job {
	out := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		out = append(out, viewLocked(job))
	}
	return out
}

// pruneTerminalLocked keeps only the most recent maxTerminalJobs terminal jobs,
// deleting the oldest by CompletedAt. Active (pending/running) jobs are always
// retained. Caller must hold m.mu.
// sortJobsNewestFirst orders jobs for display, most recent first. ListJobs
// walks a map, so the comparator has to be a total order or that random order
// leaks into results whenever two jobs share a timestamp.
func sortJobsNewestFirst(jobs []*Job) {
	sort.Slice(jobs, func(i, j int) bool {
		a, b := jobs[i], jobs[j]
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.After(b.StartedAt)
		}
		if a.Seq != b.Seq {
			return a.Seq > b.Seq
		}
		return a.ID < b.ID
	})
}

func (m *JobManager) pruneTerminalLocked() {
	var terminal []*Job
	for _, job := range m.jobs {
		if isTerminalStatus(job.Status) {
			terminal = append(terminal, job)
		}
	}
	if len(terminal) <= maxTerminalJobs {
		return
	}
	// Oldest first; the pruner deletes from the front, so a comparator that
	// leaves ties unordered would delete an arbitrary subset of jobs that
	// finished in the same clock tick. Seq then ID make this a total order.
	sort.Slice(terminal, func(i, j int) bool {
		a, b := terminal[i], terminal[j]
		if !a.CompletedAt.Equal(b.CompletedAt) {
			return a.CompletedAt.Before(b.CompletedAt)
		}
		if a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		return a.ID < b.ID
	})
	for _, job := range terminal[:len(terminal)-maxTerminalJobs] {
		delete(m.jobs, job.ID)
	}
}

// flush atomically writes the current job state to disk. flushMu is held across
// the whole snapshot-and-write so that when flushes overlap the last writer
// always captures the freshest state; otherwise a stale snapshot could win the
// write race and persist while dirty is cleared.
func (m *JobManager) flush() {
	if m.persistPath == "" {
		return
	}
	if err := m.write(); err != nil {
		m.warn("failed to write jobs file", "err", err)
		return
	}
	m.dirty.Store(false)
}

func (m *JobManager) write() error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()

	m.mu.RLock()
	file := jobsFile{Version: jobsFileVersion, Jobs: m.snapshotLocked()}
	m.mu.RUnlock()

	data, err := json.MarshalIndent(&file, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal jobs: %w", err)
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return fmt.Errorf("create jobs directory: %w", err)
	}
	return writeFile(m.persistPath, data, 0o644)
}

func (m *JobManager) flushLoop() {
	defer close(m.flushDone)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if m.dirty.Load() {
				m.flush()
			}
		case <-m.stopFlush:
			return
		}
	}
}

// Stop halts the background flusher, performs a final flush and releases the
// server lock, so the next server to start adopts this one's jobs. Idempotent.
func (m *JobManager) Stop() {
	if m.persistPath == "" || m.stopFlush == nil {
		return
	}
	// Once only: after the unlock another server may adopt and delete this
	// server's file, and a second flush would leave an orphan no one adopts.
	m.stopOnce.Do(func() {
		close(m.stopFlush)
		<-m.flushDone
		m.flush()
		if m.serverLock != nil {
			_ = m.serverLock.Unlock()
		}
	})
}

// CreateJob returns the existing pending/running job for siteKey if one exists,
// otherwise creates and returns a new one.
func (m *JobManager) CreateJob(siteKey string, incremental bool) (*Job, error) {
	m.mu.Lock()
	if job := m.activeJobLocked(siteKey); job != nil {
		m.mu.Unlock()
		return job, nil
	}
	job := m.newJobLocked(siteKey, incremental)
	m.mu.Unlock()

	m.flush()
	return job, nil
}

// StartJob creates a job for siteKey and reserves the site for its crawl until
// FinishJob. created is false when the site already has an active job, which
// is returned instead. If an earlier crawl is still shutting down, StartJob
// waits up to wait for it and then returns that job with created false.
// acquire, if set, runs once the site is free and before the job exists; its
// error is returned as is, and FinishJob calls the release it returns.
func (m *JobManager) StartJob(ctx context.Context, siteKey string, incremental bool, wait time.Duration, acquire func() (release func(), err error)) (job *Job, created bool, err error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		m.mu.Lock()
		if active := m.activeJobLocked(siteKey); active != nil {
			view := viewLocked(active)
			m.mu.Unlock()
			return view, false, nil
		}
		w := m.workers[siteKey]
		if w == nil {
			w = &siteWorker{done: make(chan struct{})}
			m.workers[siteKey] = w
			m.mu.Unlock()

			var release func()
			if acquire != nil {
				if release, err = acquire(); err != nil {
					m.mu.Lock()
					delete(m.workers, siteKey)
					m.mu.Unlock()
					close(w.done)
					return nil, false, err
				}
			}

			m.mu.Lock()
			job := m.newJobLocked(siteKey, incremental)
			w.job, w.release = job, release
			m.mu.Unlock()
			m.flush()
			return job, true, nil
		}
		m.mu.Unlock()

		select {
		case <-w.done:
		case <-timer.C:
			m.mu.RLock()
			defer m.mu.RUnlock()
			if w.job == nil {
				return nil, false, ErrSiteReserved
			}
			return viewLocked(w.job), false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

// ErrSiteReserved is returned by StartJob when its wait ends while a config
// save still holds the site.
var ErrSiteReserved = errors.New("site config is being saved")

// ReserveSite holds siteKey's slot so no crawl can start until release is
// called. It fails while a crawl or another save holds the slot. release is
// idempotent.
func (m *JobManager) ReserveSite(siteKey string) (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.workers[siteKey]; w != nil {
		if w.job == nil {
			return nil, fmt.Errorf("site %s's config is being saved", clipInput(siteKey))
		}
		return nil, fmt.Errorf("crawl running for %s; cancel_crawl or wait for it", clipInput(siteKey))
	}
	w := &siteWorker{done: make(chan struct{})}
	m.workers[siteKey] = w
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.workers, siteKey)
			m.mu.Unlock()
			close(w.done)
		})
	}, nil
}

// FinishJob releases the site lock and then the reservation StartJob took for
// jobID. Call it once the crawl has closed everything it opened.
func (m *JobManager) FinishJob(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for site, w := range m.workers {
		if w.job != nil && w.job.ID == jobID {
			if w.release != nil {
				w.release()
			}
			close(w.done)
			delete(m.workers, site)
			return
		}
	}
}

// WaitIdle waits until every crawl started with StartJob has called FinishJob,
// or ctx is done.
func (m *JobManager) WaitIdle(ctx context.Context) error {
	for {
		m.mu.RLock()
		var w *siteWorker
		for _, w = range m.workers {
			break
		}
		m.mu.RUnlock()
		if w == nil {
			return nil
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// activeJobLocked returns siteKey's pending or running job, or nil. Caller must
// hold m.mu.
func (m *JobManager) activeJobLocked(siteKey string) *Job {
	job := m.jobs[m.bysite[siteKey]]
	if job != nil && (job.Status == JobStatusPending || job.Status == JobStatusRunning) {
		return job
	}
	return nil
}

// newJobLocked registers a pending job as siteKey's active job. Caller must
// hold m.mu.
func (m *JobManager) newJobLocked(siteKey string, incremental bool) *Job {
	ctx, cancel := context.WithCancel(context.Background())
	job := &Job{
		ID:          uuid.New().String(),
		SiteKey:     siteKey,
		Status:      JobStatusPending,
		Seq:         m.seq.Add(1),
		StartedAt:   time.Now().UTC(),
		Incremental: incremental,
		ctx:         ctx,
		cancel:      cancel,
	}
	m.jobs[job.ID] = job
	m.bysite[siteKey] = job.ID
	return job
}

// GetJob returns a copy of the job with live progress, or nil.
func (m *JobManager) GetJob(jobID string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if job, exists := m.jobs[jobID]; exists {
		return viewLocked(job)
	}
	return nil
}

// GetJobBySite returns a copy of the site's active job with live progress, or nil.
func (m *JobManager) GetJobBySite(siteKey string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if jobID, exists := m.bysite[siteKey]; exists {
		if job, ok := m.jobs[jobID]; ok {
			return viewLocked(job)
		}
	}
	return nil
}

func (m *JobManager) IsRunning(siteKey string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.activeJobLocked(siteKey) != nil
}

// releaseSiteLocked frees job's site unless a newer job has already taken it.
// Caller must hold m.mu.
func (m *JobManager) releaseSiteLocked(job *Job) {
	if m.bysite[job.SiteKey] == job.ID {
		delete(m.bysite, job.SiteKey)
	}
}

func (m *JobManager) UpdateStatus(jobID string, status JobStatus, errorMsg string) {
	m.mu.Lock()
	changed := false
	if job, exists := m.jobs[jobID]; exists && !isTerminalStatus(job.Status) {
		job.Status = status
		if isTerminalStatus(status) {
			job.CompletedAt = time.Now().UTC()
			m.releaseSiteLocked(job)
		}
		if errorMsg != "" {
			job.ErrorMessage = errorMsg
		}
		if isTerminalStatus(status) {
			m.pruneTerminalLocked()
		}
		changed = true
	}
	m.mu.Unlock()

	if changed {
		m.flush()
	}
}

// AttachProgress makes reads of the job report fn's counters until
// DetachProgress, instead of the values last pushed through UpdateProgress.
func (m *JobManager) AttachProgress(jobID string, fn func() JobProgress) {
	m.mu.Lock()
	if job, exists := m.jobs[jobID]; exists {
		job.progress = fn
	}
	m.mu.Unlock()
}

// DetachProgress stores the attached source's final counters on the job and
// drops the source.
func (m *JobManager) DetachProgress(jobID string) {
	m.mu.Lock()
	if job, exists := m.jobs[jobID]; exists && job.progress != nil {
		job.applyProgress(job.progress())
		job.progress = nil
		m.dirty.Store(true)
	}
	m.mu.Unlock()
}

// SetRefused marks a job whose crawl finished but was kept back.
func (m *JobManager) SetRefused(jobID, reason string) {
	m.mu.Lock()
	if job, exists := m.jobs[jobID]; exists {
		job.Refused = reason
		m.dirty.Store(true)
	}
	m.mu.Unlock()
}

// UpdateProgress only marks the manager dirty; the background flusher writes
// to disk a few seconds later so per-page calls do not hammer disk.
func (m *JobManager) UpdateProgress(jobID string, processed, queued int64) {
	m.mu.Lock()
	if job, exists := m.jobs[jobID]; exists {
		job.PagesProcessed = processed
		job.PagesQueued = queued
		m.dirty.Store(true)
	}
	m.mu.Unlock()
}

func (m *JobManager) CancelJob(jobID string) bool {
	m.mu.Lock()
	cancelled := false
	if job, exists := m.jobs[jobID]; exists {
		if job.Status == JobStatusPending || job.Status == JobStatusRunning {
			job.cancel()
			job.Status = JobStatusCancelled
			job.CompletedAt = time.Now().UTC()
			m.releaseSiteLocked(job)
			cancelled = true
		}
	}
	if cancelled {
		m.pruneTerminalLocked()
	}
	m.mu.Unlock()

	if cancelled {
		m.flush()
	}
	return cancelled
}

func (m *JobManager) CancelAll() {
	m.mu.Lock()
	for _, job := range m.jobs {
		if job.Status == JobStatusPending || job.Status == JobStatusRunning {
			job.cancel()
			job.Status = JobStatusCancelled
			job.CompletedAt = time.Now().UTC()
			job.ErrorMessage = shutdownCancelledMsg
		}
	}
	m.bysite = make(map[string]string)
	m.pruneTerminalLocked()
	m.mu.Unlock()

	m.flush()
}

func (m *JobManager) ListJobs() []*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	jobs := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, viewLocked(job))
	}
	return jobs
}

func (m *JobManager) GetContext(jobID string) context.Context {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if job, exists := m.jobs[jobID]; exists {
		return job.ctx
	}
	return context.Background()
}

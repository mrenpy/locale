package web

import (
	"context"
	"sync"
	"time"

	"locale/internal/db"
)

// Persistent LLM runs (project-wide translation and two-phase review).
//
// Active runs are tracked in Server.runJobs separately from Server.fileJobs so
// single-file translation keeps its own slot. Durable state and checkpoints
// live in the llm_runs table (internal/db/runs.go).

// runJob tracks one active persistent LLM run in memory.
type runJob struct {
	run       *db.LLMRun
	by        string // username who started or resumed the run
	ip        string // client IP captured at start/resume for auditRunFinish
	userID    int64
	files     []string
	startIdx  int
	startedAt time.Time
	cancel    context.CancelFunc
	stop      chan struct{} // closed when the background goroutine finishes

	mu             sync.Mutex
	activeKind     string // overrides run.Kind when a review_a run chains into review_b
	activeRunID    int64  // overrides run.ID when a review_a run chains into review_b
	autoFix        bool   // Phase A: launch Phase B automatically when findings > 0
	status         string
	cursorFile     string
	cursorSeq      int
	filesTotal     int
	filesDone      int
	stringsTotal   int
	stringsDone    int
	stringsSkipped int
	stringsChecked int
	findings       int
	suggested      int
	falsePositive  int
	outdated       int
	currentFile    string
	note           string
	lastError      string
	endedAt        time.Time
}

func (j *runJob) currentKindLocked() string {
	if j.activeKind != "" {
		return j.activeKind
	}
	if j.run != nil {
		return j.run.Kind
	}
	return ""
}

func (j *runJob) currentRunIDLocked() int64 {
	if j.activeRunID != 0 {
		return j.activeRunID
	}
	if j.run != nil {
		return j.run.ID
	}
	return 0
}

// runJobFor returns the persistent run tracked in memory for project and lang,
// or nil. Finished runs older than fileJobKept are forgotten here.
func (s *Server) runJobFor(project int64, lang string) *runJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	key := jobKey{project, lang}
	job := s.runJobs[key]
	if job == nil {
		return nil
	}
	job.mu.Lock()
	stale := job.status != db.RunStatusRunning && time.Since(job.endedAt) > fileJobKept
	job.mu.Unlock()
	if stale {
		delete(s.runJobs, key)
		return nil
	}
	return job
}

// runJobActive reports whether a persistent run is currently executing for
// project and lang.
func (s *Server) runJobActive(project int64, lang string) bool {
	job := s.runJobFor(project, lang)
	if job == nil {
		return false
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return job.status == db.RunStatusRunning
}

// stopRunJobs cancels active persistent runs of a project and waits briefly
// for them to stop (for example before deleting the project or a file).
func (s *Server) stopRunJobs(project int64) {
	s.jobsMu.Lock()
	var stopped []*runJob
	for key, job := range s.runJobs {
		if key.project == project {
			stopped = append(stopped, job)
			delete(s.runJobs, key)
		}
	}
	s.jobsMu.Unlock()
	for _, job := range stopped {
		if job.cancel != nil {
			job.cancel()
		}
		if job.stop != nil {
			select {
			case <-job.stop:
			case <-time.After(5 * time.Second):
			}
		}
	}
}

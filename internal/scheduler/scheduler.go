// Package scheduler runs the cron automations.
package scheduler

import (
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/leof28/hardlinkerr/internal/config"
)

// Runner callbacks invoked by cron jobs.
type Runner struct {
	Movies func()
	Series func()
	Purge  func()
}

// Job describes a registered job for the UI.
type Job struct {
	Name string
	Spec string
	Next time.Time
	Prev time.Time
}

// Scheduler wraps robfig/cron.
type Scheduler struct {
	mu   sync.Mutex
	cron *cron.Cron
	log  *slog.Logger
	run  Runner
	jobs map[cron.EntryID]string
}

// New creates a scheduler.
func New(log *slog.Logger, run Runner) *Scheduler {
	return &Scheduler{cron: cron.New(), log: log, run: run}
}

// Validate checks a 5-field cron expression.
func Validate(spec string) error {
	_, err := cron.ParseStandard(spec)
	return err
}

// Setup re-registers jobs from config.
func (s *Scheduler) Setup(cfg config.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cron.Stop()
	s.cron = cron.New()
	s.jobs = map[cron.EntryID]string{}
	add := func(name, spec string, fn func()) {
		if fn == nil {
			return
		}
		id, err := s.cron.AddFunc(spec, fn)
		if err != nil {
			s.log.Error("cron invalide", "job", name, "spec", spec, "err", err)
			return
		}
		s.jobs[id] = name
	}
	if cfg.AutoSync.Enabled {
		add("Synchronisation films", cfg.AutoSync.CronSchedule, s.run.Movies)
	}
	if cfg.SeriesAutoCheck.Enabled && cfg.SeriesCheck.Enabled {
		add("Vérification séries", cfg.SeriesAutoCheck.CronSchedule, s.run.Series)
	}
	if cfg.Cleanup.Quarantine {
		add("Purge quarantaine", "17 4 * * *", s.run.Purge)
	}
	s.cron.Start()
}

// Jobs lists registered jobs.
func (s *Scheduler) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Job
	for _, e := range s.cron.Entries() {
		out = append(out, Job{Name: s.jobs[e.ID], Next: e.Next, Prev: e.Prev})
	}
	return out
}

// Next returns the next run of a named job.
func (s *Scheduler) Next(name string) time.Time {
	for _, j := range s.Jobs() {
		if j.Name == name {
			return j.Next
		}
	}
	return time.Time{}
}

// Stop stops the scheduler.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	<-s.cron.Stop().Done()
}

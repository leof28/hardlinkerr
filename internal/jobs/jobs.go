// Package jobs runs one background operation at a time and publishes its
// progress to subscribers (the UI's server-sent events stream).
package jobs

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrBusy is returned when a job is already running.
var ErrBusy = errors.New("une opération est déjà en cours")

// Status is a snapshot of the current (or last) job.
type Status struct {
	Running  bool
	Kind     string
	Label    string
	Phase    string
	Done     int
	Total    int
	Started  time.Time
	Finished time.Time
	Err      string
	Summary  string
	Seq      uint64 // increments each time a job finishes
}

// Percent returns progress 0..100 (-1 when indeterminate).
func (s Status) Percent() int {
	if s.Total <= 0 {
		return -1
	}
	p := s.Done * 100 / s.Total
	if p > 100 {
		p = 100
	}
	return p
}

// Elapsed returns the running or final duration.
func (s Status) Elapsed() time.Duration {
	if s.Started.IsZero() {
		return 0
	}
	end := s.Finished
	if s.Running || end.IsZero() {
		end = time.Now()
	}
	return end.Sub(s.Started).Round(100 * time.Millisecond)
}

// Func is a job body. report updates the progress.
type Func func(ctx context.Context, report func(phase string, done, total int)) (summary string, err error)

// Manager runs jobs one at a time.
type Manager struct {
	mu     sync.Mutex
	cur    Status
	cancel context.CancelFunc
	subs   map[chan struct{}]struct{}
	idle   []func()
}

// New creates a manager.
func New() *Manager { return &Manager{subs: map[chan struct{}]struct{}{}} }

// OnIdle registers a callback invoked (in its own goroutine) after each job.
func (m *Manager) OnIdle(fn func()) {
	m.mu.Lock()
	m.idle = append(m.idle, fn)
	m.mu.Unlock()
}

// Start launches fn in the background.
func (m *Manager) Start(kind, label string, fn Func) error {
	m.mu.Lock()
	if m.cur.Running {
		m.mu.Unlock()
		return ErrBusy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	m.cancel = cancel
	seq := m.cur.Seq
	m.cur = Status{Running: true, Kind: kind, Label: label, Phase: "Démarrage", Started: time.Now(), Seq: seq}
	m.mu.Unlock()
	m.notify()

	go func() {
		defer cancel()
		summary, err := fn(ctx, func(phase string, done, total int) {
			m.mu.Lock()
			m.cur.Phase, m.cur.Done, m.cur.Total = phase, done, total
			m.mu.Unlock()
			m.notify()
		})
		m.mu.Lock()
		m.cur.Running = false
		m.cur.Finished = time.Now()
		m.cur.Summary = summary
		m.cur.Seq++
		if err != nil {
			m.cur.Err = err.Error()
			if errors.Is(err, context.Canceled) {
				m.cur.Err = "Opération annulée"
			}
		}
		idle := append([]func(){}, m.idle...)
		m.mu.Unlock()
		m.notify()
		for _, f := range idle {
			go f()
		}
	}()
	return nil
}

// Cancel stops the running job.
func (m *Manager) Cancel() {
	m.mu.Lock()
	if m.cur.Running && m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
}

// Status returns the current status.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur
}

// Subscribe returns a channel signalled (coalesced) on every change.
func (m *Manager) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subs, ch)
		m.mu.Unlock()
	}
}

func (m *Manager) notify() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

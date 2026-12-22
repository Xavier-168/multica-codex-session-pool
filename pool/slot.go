// Package pool keeps one unused resource ready for its first, exclusive owner.
// A claimed resource cannot be returned. Reusing a conversation is a separate job.
package pool

import (
	"context"
	"sync"
	"time"
)

// Slot owns idle resources only. Prepare must honor cancellation and clean up
// partial work on error. Dispose is never called for a transferred resource.
type Slot[T any] struct {
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}

	mu      sync.Mutex
	idle    *T
	ended   <-chan struct{}
	changed chan struct{}
}

// New starts asynchronous preparation. Failures back off; callers never block
// on a launch. Give parent the service lifetime, not a single request lifetime.
func New[T any](parent context.Context, prepare func(context.Context) (T, error), dispose func(T)) *Slot[T] {
	return NewMonitored(parent, prepare, dispose, nil)
}

// NewMonitored also watches the lifetime of each idle resource. The channel
// returned by ended must be closed (not sent to) on exit. Nil disables it.
func NewMonitored[T any](parent context.Context, prepare func(context.Context) (T, error), dispose func(T), ended func(T) <-chan struct{}) *Slot[T] {
	ctx, stop := context.WithCancel(parent)
	s := &Slot[T]{ctx: ctx, stop: stop, done: make(chan struct{}), changed: make(chan struct{})}
	go s.maintain(prepare, dispose, ended)
	return s
}

// Call with mu held. Readiness must reflect exit even before the worker wakes.
func (s *Slot[T]) available() bool {
	select {
	case <-s.ended:
		return false
	default:
		return s.idle != nil && s.ctx.Err() == nil
	}
}

// Broadcast each transition on a fresh channel. A late exit or claim from
// one generation can never consume the next generation's refill signal.
func (s *Slot[T]) update(v *T, ended <-chan struct{}) {
	s.idle, s.ended = v, ended
	close(s.changed)
	s.changed = make(chan struct{})
}

// Take returns immediately. Match must be a fast, side-effect-free check.
// Check process health and the execution environment again after transfer.
func (s *Slot[T]) Take(match func(T) bool) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available() || !match(*s.idle) {
		var zero T
		return zero, false
	}
	v := *s.idle
	s.update(nil, nil)
	return v, true
}

// WaitReady waits for availability, without reserving the item. For health
// checks and tests only: live requests should fall back on a miss.
func (s *Slot[T]) WaitReady(ctx context.Context) error {
	for {
		s.mu.Lock()
		ready, ch := s.available(), s.changed
		s.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// Close stops the worker and disposes any unused item. Safe to call twice.
func (s *Slot[T]) Close() { s.stop(); <-s.done }

// offer returns true if a caller took ownership, even when exit or
// cancellation became ready at the same time as the transfer.
func (s *Slot[T]) offer(v *T, ended <-chan struct{}) bool {
	s.mu.Lock()
	s.update(v, ended)
	taken := s.changed
	s.mu.Unlock()
	select {
	case <-s.ctx.Done():
	case <-ended:
	case <-taken:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idle == nil {
		return true
	}
	s.update(nil, nil)
	return false
}

func (s *Slot[T]) maintain(prepare func(context.Context) (T, error), dispose func(T), ended func(T) <-chan struct{}) {
	defer close(s.done)
	delay := time.Second
	for s.ctx.Err() == nil {
		v, err := prepare(s.ctx)
		if err == nil {
			var exit <-chan struct{}
			if ended != nil {
				exit = ended(v)
			}
			started := time.Now()
			if s.offer(&v, exit) {
				delay = time.Second
				continue
			}
			dispose(v)
			if s.ctx.Err() != nil {
				return
			}
			if time.Since(started) >= time.Minute {
				delay = time.Second
			}
		}
		// A process which repeatedly dies just after startup must not spin.
		timer := time.NewTimer(delay)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, time.Minute)
	}
}

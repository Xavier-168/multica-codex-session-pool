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
	ctx    context.Context
	stop   context.CancelFunc
	refill chan struct{}
	done   chan struct{}
	mu     sync.Mutex
	idle   *T
	ready  chan struct{}
}

// New starts asynchronous preparation. Failures back off; callers never block
// on a launch. Give parent the service lifetime, not a single request lifetime.
func New[T any](parent context.Context, prepare func(context.Context) (T, error), dispose func(T)) *Slot[T] {
	ctx, stop := context.WithCancel(parent)
	s := &Slot[T]{ctx: ctx, stop: stop, refill: make(chan struct{}, 1), done: make(chan struct{}), ready: make(chan struct{})}
	go s.maintain(prepare, dispose)
	return s
}

// Take returns immediately. Match must be a fast, side-effect-free check.
// Check process health and the execution environment again after transfer.
func (s *Slot[T]) Take(match func(T) bool) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.idle == nil || !match(*s.idle) {
		var zero T
		return zero, false
	}
	v := *s.idle
	s.idle = nil
	s.ready = make(chan struct{})
	s.refill <- struct{}{}
	return v, true
}

// WaitReady waits for availability, without reserving the item. For health
// checks and tests only: live requests should fall back on a miss.
func (s *Slot[T]) WaitReady(ctx context.Context) error {
	s.mu.Lock()
	ch := s.ready
	s.mu.Unlock()
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return s.ctx.Err()
	}
}

// Close stops the worker and disposes any unused item. Safe to call twice.
func (s *Slot[T]) Close() { s.stop(); <-s.done }

func (s *Slot[T]) maintain(prepare func(context.Context) (T, error), dispose func(T)) {
	defer close(s.done)
	delay := time.Second
	for s.ctx.Err() == nil {
		v, err := prepare(s.ctx)
		if err != nil {
			timer := time.NewTimer(delay)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = min(2*delay, time.Minute)
			continue
		}
		delay = time.Second
		s.mu.Lock()
		s.idle = &v
		close(s.ready)
		s.mu.Unlock()
		select {
		case <-s.ctx.Done():
			s.mu.Lock()
			unclaimed := s.idle != nil
			s.idle = nil
			s.mu.Unlock()
			if unclaimed {
				dispose(v)
			}
			return
		case <-s.refill:
		}
	}
}

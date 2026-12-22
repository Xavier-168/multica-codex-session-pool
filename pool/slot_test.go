package pool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExclusiveClaimAndRefill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var starts, claims, disposed atomic.Int32
	s := New(ctx, func(context.Context) (int32, error) { return starts.Add(1), nil }, func(id int32) { disposed.Add(id) })
	defer s.Close()
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Take(func(int32) bool { return false }); ok {
		t.Fatal("wrong profile")
	}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := s.Take(func(id int32) bool { return id == 1 }); ok {
				claims.Add(1)
			}
		}()
	}
	wg.Wait()
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if claims.Load() != 1 || starts.Load() != 2 || disposed.Load() != 2 {
		t.Fatalf("claims=%d, starts=%d, disposed ID=%d", claims.Load(), starts.Load(), disposed.Load())
	}
	if _, ok := s.Take(func(int32) bool { return true }); ok {
		t.Fatal("claimed after close")
	}
}

func TestNonblockingMissAndShutdown(t *testing.T) {
	started := make(chan struct{})
	var dropped atomic.Int32
	s := New(context.Background(), func(ctx context.Context) (int, error) {
		close(started)
		<-ctx.Done()
		return 1, nil
	}, func(int) { dropped.Add(1) })
	<-started
	if _, ok := s.Take(func(int) bool { return true }); ok {
		t.Fatal("blocked launch was claimed")
	}
	s.Close()
	if dropped.Load() != 1 {
		t.Fatal("resource returned during shutdown leaked")
	}
}

func TestFailedLaunchBacksOff(t *testing.T) {
	var calls atomic.Int32
	attempted := make(chan struct{})
	s := New(context.Background(), func(context.Context) (int, error) {
		if calls.Add(1) == 1 {
			close(attempted)
		}
		return 0, errors.New("offline")
	}, func(int) { t.Error("disposed failed launch") })
	<-attempted
	s.Close()
	if calls.Load() != 1 {
		t.Fatal("busy retry")
	}
}

func TestMonitoredTransferIgnoresLateExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type process struct{ exit chan struct{} }
	var disposed atomic.Int32
	s := NewMonitored(ctx, func(context.Context) (*process, error) {
		return &process{exit: make(chan struct{})}, nil
	}, func(*process) { disposed.Add(1) }, func(p *process) <-chan struct{} { return p.exit })
	defer s.Close()
	for i := 0; i < 100; i++ {
		if err := s.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		p, ok := s.Take(func(*process) bool { return true })
		if !ok {
			t.Fatal("refill not available")
		}
		close(p.exit)
	}
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if disposed.Load() != 1 {
		t.Fatalf("disposed %d, expected only the final unused resource", disposed.Load())
	}
}

func TestMonitoredExitAndShutdownDisposeOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var disposed atomic.Int32
	exit := make(chan struct{})
	s := NewMonitored(ctx, func(context.Context) (int, error) { return 1, nil },
		func(int) { disposed.Add(1) }, func(int) <-chan struct{} { return exit })
	defer s.Close()
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	close(exit)
	if _, ok := s.Take(func(int) bool { return true }); ok {
		t.Fatal("claimed exited resource")
	}
	s.Close()
	if disposed.Load() != 1 {
		t.Fatalf("disposed %d times", disposed.Load())
	}
}

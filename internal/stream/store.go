// Package stream provides a channel-driven, lock-free-read state store for sensor processors.
package stream

import (
	"sync"
	"sync/atomic"
)

const defaultBuffer = 128

type op[S any] struct {
	fn   func(*S) bool
	done chan struct{}
}

// Option configures a Store.
type Option[S any, Snap any] func(*storeConfig[S, Snap])

type storeConfig[S any, Snap any] struct {
	buffer  int
	onClose func(*S)
}

// WithBuffer sets the inbox channel capacity for asynchronous updates.
func WithBuffer[S any, Snap any](n int) Option[S, Snap] {
	return func(c *storeConfig[S, Snap]) {
		if n > 0 {
			c.buffer = n
		}
	}
}

// WithOnClose registers a hook run on the owner goroutine after Close drains queued ops.
func WithOnClose[S any, Snap any](fn func(*S)) Option[S, Snap] {
	return func(c *storeConfig[S, Snap]) {
		c.onClose = fn
	}
}

// Store serializes mutations to S on one goroutine and publishes Snap via atomic.Pointer.
type Store[S any, Snap any] struct {
	inbox     chan op[S]
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	snap      atomic.Pointer[Snap]
	buildSnap func(*S) Snap
	onClose   func(*S)
}

// NewStore initializes a Store, starts its owner goroutine, and publishes the initial snapshot.
func NewStore[S any, Snap any](initial S, buildSnap func(*S) Snap, opts ...Option[S, Snap]) *Store[S, Snap] {
	cfg := storeConfig[S, Snap]{buffer: defaultBuffer}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	s := &Store[S, Snap]{
		inbox:     make(chan op[S], cfg.buffer),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
		buildSnap: buildSnap,
		onClose:   cfg.onClose,
	}
	state := initial
	if buildSnap != nil {
		initSnap := buildSnap(&state)
		s.snap.Store(&initSnap)
	} else {
		var zero Snap
		s.snap.Store(&zero)
	}
	go s.loop(&state)
	return s
}

func (s *Store[S, Snap]) loop(state *S) {
	defer close(s.doneCh)
	for {
		select {
		case item := <-s.inbox:
			s.exec(state, item)
		case <-s.stopCh:
			for {
				select {
				case item := <-s.inbox:
					s.exec(state, item)
				default:
					if s.onClose != nil {
						s.onClose(state)
					}
					return
				}
			}
		}
	}
}

func (s *Store[S, Snap]) exec(state *S, item op[S]) {
	if item.fn != nil && item.fn(state) && s.buildSnap != nil {
		next := s.buildSnap(state)
		s.snap.Store(&next)
	}
	if item.done != nil {
		close(item.done)
	}
}

// Snapshot returns the latest published snapshot without locking.
func (s *Store[S, Snap]) Snapshot() Snap {
	p := s.snap.Load()
	if p == nil {
		var zero Snap
		return zero
	}
	return *p
}

// Send queues an async update; returns false if the Store is closed.
func (s *Store[S, Snap]) Send(fn func(*S) bool) bool {
	if fn == nil {
		return false
	}
	select {
	case <-s.stopCh:
		return false
	default:
	}
	select {
	case <-s.stopCh:
		return false
	case s.inbox <- op[S]{fn: fn}:
		return true
	}
}

// Do runs fn on the owner goroutine and waits for any resulting snapshot publication.
func (s *Store[S, Snap]) Do(fn func(*S) bool) bool {
	if fn == nil {
		return false
	}
	select {
	case <-s.stopCh:
		return false
	default:
	}
	done := make(chan struct{})
	select {
	case <-s.stopCh:
		return false
	case s.inbox <- op[S]{fn: fn, done: done}:
	}
	select {
	case <-done:
		return true
	case <-s.doneCh:
		return false
	}
}

// Sync blocks until all prior Send operations have been processed.
func (s *Store[S, Snap]) Sync() bool {
	return s.Do(func(*S) bool { return false })
}

// Close drains queued updates, runs WithOnClose, and stops the owner goroutine.
func (s *Store[S, Snap]) Close() error {
	s.closeOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
	})
	return nil
}

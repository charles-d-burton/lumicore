package stream_test

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/charles-d-burton/lumicore/internal/stream"
)

type counterState struct {
	values map[string]int
}

type counterSnap struct {
	values map[string]int
	total  int
}

func buildCounterSnap(s *counterState) counterSnap {
	cp := make(map[string]int, len(s.values))
	total := 0
	for k, v := range s.values {
		cp[k] = v
		total += v
	}
	return counterSnap{values: cp, total: total}
}

func TestStoreConcurrentStreamAndLockFreeSnapshot(t *testing.T) {
	var flushed atomic.Int64
	st := stream.NewStore(
		counterState{values: make(map[string]int)},
		buildCounterSnap,
		stream.WithBuffer[counterState, counterSnap](32),
		stream.WithOnClose[counterState, counterSnap](func(s *counterState) {
			sum := 0
			for _, v := range s.values {
				sum += v
			}
			flushed.Store(int64(sum))
		}),
	)

	const workers = 8
	const perWorker = 50
	var wg sync.WaitGroup

	// Concurrent writers streaming via both Send and Do
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := "sensor"
			for i := range perWorker {
				if i%2 == 0 {
					st.Send(func(s *counterState) bool {
						s.values[key]++
						return true
					})
				} else {
					st.Do(func(s *counterState) bool {
						s.values[key]++
						return true
					})
				}
			}
		}(w)
	}

	// Concurrent lock-free readers
	stopReads := make(chan struct{})
	var readWG sync.WaitGroup
	for range 4 {
		readWG.Go(func() {
			for {
				select {
				case <-stopReads:
					return
				default:
					snap := st.Snapshot()
					if snap.total < 0 || snap.total != snap.values["sensor"] {
						t.Errorf("inconsistent snapshot: %+v", snap)
						return
					}
				}
			}
		})
	}

	wg.Wait()
	if !st.Sync() {
		t.Fatalf("Sync failed while store open")
	}
	close(stopReads)
	readWG.Wait()

	want := workers * perWorker
	if got := st.Snapshot().total; got != want {
		t.Fatalf("expected total=%d, got %d", want, got)
	}

	// Close is idempotent, drains queued ops, and runs WithOnClose hook
	if err := st.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close returned error: %v", err)
	}
	if flushed.Load() != int64(want) {
		t.Fatalf("expected onClose flush=%d, got %d", want, flushed.Load())
	}

	// Operations after Close cleanly return false without blocking or panicking
	if st.Send(func(*counterState) bool { return true }) {
		t.Fatalf("expected Send after Close to return false")
	}
	if st.Do(func(*counterState) bool { return true }) {
		t.Fatalf("expected Do after Close to return false")
	}
	if got := st.Snapshot().total; got != want {
		t.Fatalf("expected last snapshot to remain readable after Close, got %d", got)
	}
}

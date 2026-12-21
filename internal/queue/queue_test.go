package queue

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueue(t *testing.T) {
	var running, most, done atomic.Int32
	release := make(chan struct{})
	q := New(5, func(ctx context.Context, n int) {
		now := running.Add(1)
		for {
			m := most.Load()
			if now <= m || most.CompareAndSwap(m, now) {
				break
			}
		}
		<-release
		running.Add(-1)
		done.Add(1)
	})
	ctx, cancel := context.WithCancel(context.Background())
	q.Start(ctx, 2)

	added := 0
	for i := range 20 {
		if q.Add(i) {
			added++
		}
	}
	// 2 running at most, 5 waiting: a burst of 20 leaves some refused, never blocking the caller.
	if added < 5 || added > 7 {
		t.Errorf("added %d of 20, want the queue's size plus the jobs already taken", added)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for done.Load() < int32(added) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if done.Load() != int32(added) || most.Load() > 2 {
		t.Errorf("done %d of %d, at most %d at once (want 2)", done.Load(), added, most.Load())
	}
	cancel()
	q.Wait()

	var nilQ *Queue[int]
	if nilQ.Add(1) {
		t.Error("a nil queue took a job")
	}
	nilQ.Wait()
}

func TestStopDropsWaitingJobs(t *testing.T) {
	var mu sync.Mutex
	var ran []int
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q := New(5, func(_ context.Context, n int) { mu.Lock(); ran = append(ran, n); mu.Unlock() })
	q.Add(1)
	q.Start(ctx, 1)
	q.Wait()
	if len(ran) != 0 {
		t.Errorf("ran %v after the context ended", ran)
	}
}

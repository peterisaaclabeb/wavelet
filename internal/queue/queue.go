// Package queue runs jobs in the background with a fixed number of workers, so a burst of messages (a 300-photo
// album, a pile of voice notes) can't start hundreds of downloads or transcriptions at once.
package queue

import (
	"context"
	"sync"
)

// Queue holds jobs until a worker is free. It never blocks the caller: when it is full, Add refuses the job.
type Queue[T any] struct {
	jobs chan T
	run  func(context.Context, T)
	wg   sync.WaitGroup
}

// New makes a queue of up to size waiting jobs, each done by run.
func New[T any](size int, run func(ctx context.Context, job T)) *Queue[T] {
	return &Queue[T]{jobs: make(chan T, size), run: run}
}

// Start starts the workers; they stop when ctx ends (waiting jobs are dropped).
func (q *Queue[T]) Start(ctx context.Context, workers int) {
	for range workers {
		q.wg.Add(1)
		go func() {
			defer q.wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-q.jobs:
					if ctx.Err() == nil {
						q.run(ctx, job)
					}
				}
			}
		}()
	}
}

// Add queues a job, and reports false when the queue is full (or nil: the feature is off).
func (q *Queue[T]) Add(job T) bool {
	if q == nil {
		return false
	}
	select {
	case q.jobs <- job:
		return true
	default:
		return false
	}
}

// Wait returns once the workers have stopped (after Start's ctx has ended).
func (q *Queue[T]) Wait() {
	if q != nil {
		q.wg.Wait()
	}
}

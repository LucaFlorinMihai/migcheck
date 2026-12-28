package load

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// run calls OpenLoop for d with q.
func run(d time.Duration, q func(context.Context) error) Stats {
	stop := make(chan struct{})
	time.AfterFunc(d, func() { close(stop) })
	return OpenLoop(context.Background(), stop, Rate, DelayedAfter, q)
}

// runBlocked runs OpenLoop for d with queries that need one of slots and none
// of which can end before d is over, as behind a lock.
func runBlocked(t *testing.T, slots int, d time.Duration) Stats {
	t.Helper()
	free := make(chan struct{}, slots)
	gate := make(chan struct{})
	time.AfterFunc(d, func() { close(gate) })
	return run(d, func(context.Context) error {
		free <- struct{}{}
		defer func() { <-free }()
		<-gate
		return nil
	})
}

func TestOpenLoopCountsQueuedQueries(t *testing.T) {
	// 8 slots, all blocked for one second, 200 queries/s scheduled
	stats := runBlocked(t, 8, time.Second)
	// a closed loop would report at most 8
	if stats.Delayed < 150 {
		t.Fatalf("delayed = %d, want >= 150", stats.Delayed)
	}
}

func TestOpenLoopQuickQueries(t *testing.T) {
	stats := run(time.Second, func(context.Context) error { return nil })

	if stats.Delayed != 0 || stats.Failed != 0 {
		t.Errorf("stats = %+v, want nothing delayed or failed", stats)
	}
	// Loose: the rate is kept, not exceeded.
	if stats.Total < Rate/2 || stats.Total > Rate*3/2 {
		t.Errorf("Total = %d in one second, want about %d", stats.Total, Rate)
	}
}

// Delayed is about time only.
func TestOpenLoopLateFailure(t *testing.T) {
	stats := run(100*time.Millisecond, func(context.Context) error {
		time.Sleep(2 * DelayedAfter)
		return errors.New("late")
	})

	if stats.Total == 0 || stats.Delayed != stats.Total || stats.Failed != stats.Total {
		t.Errorf("stats = %+v, want every query both delayed and failed", stats)
	}
}

func TestOpenLoopEndsWithContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	done := make(chan Stats)
	go func() {
		done <- OpenLoop(ctx, nil, Rate, DelayedAfter, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
	}()

	select {
	case stats := <-done:
		if stats.Total == 0 || stats.Failed != stats.Total {
			t.Errorf("stats = %+v, want every query failed", stats)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OpenLoop did not return after the context ended")
	}
}

// A query that Postgres cancels to break a deadlock is counted apart too.
func TestOpenLoopCountsDeadlocks(t *testing.T) {
	for code, deadlock := range map[string]bool{"40P01": true, "23505": false} {
		stats := run(100*time.Millisecond, func(context.Context) error {
			return fmt.Errorf("exec: %w", &pgconn.PgError{Code: code})
		})

		want := Stats{Total: stats.Total, Failed: stats.Total, Delayed: stats.Delayed}
		if deadlock {
			want.Deadlocks = stats.Total
		}
		if stats.Total == 0 || stats != want {
			t.Errorf("SQLSTATE %s: stats = %+v, want %+v", code, stats, want)
		}
	}
}

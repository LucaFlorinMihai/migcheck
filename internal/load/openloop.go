// Package load sends queries to the tables while a migration runs and counts
// the ones that are delayed.
package load

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
)

const (
	Rate         = 200 // queries per second, over all tables
	DelayedAfter = estimate.DelayedAfter
	MaxConns     = 50
)

// deadlockCode is the SQLSTATE deadlock_detected.
const deadlockCode = "40P01"

// Stats counts the queries of a load. A query can be both delayed and failed.
// Deadlocks are the failed ones that Postgres cancelled to break a deadlock.
type Stats struct{ Total, Delayed, Failed, Deadlocks int }

// OpenLoop calls q rate times a second until stop is closed or ctx is done, and
// returns when every call has. A call starts on schedule whether or not the
// earlier ones have returned, and its latency is counted from the scheduled
// time, so that the calls that queue behind slow ones are delayed too.
func OpenLoop(ctx context.Context, stop <-chan struct{}, rate int, delayedAfter time.Duration,
	q func(context.Context) error) Stats {
	var (
		mu    sync.Mutex
		stats Stats
		calls sync.WaitGroup
	)
	start := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for i := 0; ; i++ {
		at := start.Add(time.Duration(i) * time.Second / time.Duration(rate))
		timer.Reset(time.Until(at))
		select {
		case <-stop:
		case <-ctx.Done():
		case <-timer.C:
			calls.Go(func() {
				err := q(ctx)
				late := time.Since(at) > delayedAfter
				mu.Lock()
				defer mu.Unlock()
				stats.Total++
				if late {
					stats.Delayed++
				}
				if err != nil {
					stats.Failed++
				}
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == deadlockCode {
					stats.Deadlocks++
				}
			})
			continue
		}
		calls.Wait()
		return stats
	}
}

package observe

import "time"

// SampleInterval is how often the locks of a statement outside a transaction are
// read. A lock counts for one interval more than the time between the first and
// the last read that saw it.
const SampleInterval = 10 * time.Millisecond

// sampler reads locks every SampleInterval, or less often if reading takes
// longer.
type sampler struct {
	stop chan struct{}
	done chan struct{} // closed when the goroutine ends; the fields below are then final
	held map[lockKey]time.Duration
	// blind is the longest time from the start of a read, or of the sampler, to
	// the end of the next one. A lock can live that long without being seen.
	blind    time.Duration
	lastRead time.Time // when the last read, or the sampler, started
	err      error
}

// startSampler samples with read in its own goroutine until finish is called or
// read fails.
func startSampler(read func() ([]lockKey, error)) *sampler {
	s := &sampler{
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		held:     map[lockKey]time.Duration{},
		lastRead: time.Now(),
	}
	go s.run(read)
	return s
}

func (s *sampler) run(read func() ([]lockKey, error)) {
	defer close(s.done)
	ticker := time.NewTicker(SampleInterval)
	defer ticker.Stop()
	first := map[lockKey]time.Time{}
	for {
		now := time.Now()
		locks, err := read()
		s.blind = max(s.blind, time.Since(s.lastRead))
		s.lastRead = now
		if err != nil {
			s.err = err
			return
		}
		for _, k := range locks {
			if _, ok := first[k]; !ok {
				first[k] = now
			}
			// A lock seen once counts for one interval.
			s.held[k] = now.Sub(first[k]) + SampleInterval
		}
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}
	}
}

// finish stops sampling, waits for the goroutine to end and returns how long
// each lock was seen, and blind.
func (s *sampler) finish() (held map[lockKey]time.Duration, blind time.Duration, err error) {
	// Nothing is read after this, so the last blind time ends here.
	end := time.Now()
	close(s.stop)
	<-s.done
	return s.held, max(s.blind, end.Sub(s.lastRead)), s.err
}

package observe

import "time"

const sampleInterval = 10 * time.Millisecond

// sampler reads locks every sampleInterval. A lock that lives shorter than that
// can be missed.
type sampler struct {
	stop chan struct{}
	done chan struct{} // closed when the goroutine ends; held and err are then final
	held map[lockKey]time.Duration
	err  error
}

// startSampler samples with read in its own goroutine until finish is called or
// read fails.
func startSampler(read func() ([]lockKey, error)) *sampler {
	s := &sampler{
		stop: make(chan struct{}),
		done: make(chan struct{}),
		held: map[lockKey]time.Duration{},
	}
	go s.run(read)
	return s
}

func (s *sampler) run(read func() ([]lockKey, error)) {
	defer close(s.done)
	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	first := map[lockKey]time.Time{}
	for {
		now := time.Now()
		locks, err := read()
		if err != nil {
			s.err = err
			return
		}
		for _, k := range locks {
			if _, ok := first[k]; !ok {
				first[k] = now
			}
			// A lock seen once counts for one interval.
			s.held[k] = now.Sub(first[k]) + sampleInterval
		}
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}
	}
}

// finish stops sampling, waits for the goroutine to end and returns how long
// each lock was seen.
func (s *sampler) finish() (map[lockKey]time.Duration, error) {
	close(s.stop)
	<-s.done
	return s.held, s.err
}

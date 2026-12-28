package observe

import (
	"testing"
	"time"
)

// A lock can live unseen for as long as two samples are apart, which a slow read
// makes longer than the interval.
func TestSamplerBlind(t *testing.T) {
	const slow = 30 * time.Millisecond
	s := startSampler(func() ([]lockKey, error) {
		time.Sleep(slow)
		return nil, nil
	})
	time.Sleep(3 * slow)
	_, blind, err := s.finish()
	if err != nil {
		t.Fatal(err)
	}
	if blind < slow {
		t.Errorf("blind = %v, want at least %v", blind, slow)
	}
}

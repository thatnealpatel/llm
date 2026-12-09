package agent

import "time"

type sample struct {
	T time.Time
	V float64
}

type tracker struct {
	ring []sample
	pos  int
	n    int
}

func newTracker(size int) tracker {
	return tracker{ring: make([]sample, size)}
}

func (t *tracker) Record(v float64) {
	t.ring[t.pos] = sample{T: time.Now(), V: v}
	t.pos = (t.pos + 1) % len(t.ring)
	t.n++
}

func (t *tracker) Last() (sample, bool) {
	if t.n == 0 {
		return sample{}, false
	}
	idx := (t.pos - 1 + len(t.ring)) % len(t.ring)
	return t.ring[idx], true
}

func (t *tracker) Mean(window time.Duration) float64 {
	count := min(t.n, len(t.ring))
	start := (t.pos - count + len(t.ring)) % len(t.ring)
	cutoff := time.Now().Add(-window)
	var (
		sum      float64
		included int
	)
	for i := range count {
		sample := t.ring[(start+i)%len(t.ring)]
		if sample.T.Before(cutoff) {
			continue
		}
		sum += sample.V
		included++
	}
	if included == 0 {
		return 0
	}
	return sum / float64(included)
}

type runtimeTelemetry struct {
	inferTime   time.Duration
	toolTime    time.Duration
	toolCalls   int
	compactions int
}

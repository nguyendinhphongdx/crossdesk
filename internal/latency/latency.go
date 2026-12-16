// Package latency keeps recent round-trip times of one connection and tells a
// steady slow network apart from a fast one that stalls every now and then.
package latency

import (
	"sort"
	"sync"
	"time"
)

const (
	// PingEvery is how often each side measures. Stalls can be as short as
	// 100 ms and come twice a second, so sampling has to be fairly dense.
	// It is deliberately not a divisor of 500 ms.
	PingEvery = 370 * time.Millisecond

	window     = 100 // samples kept, about 37 s
	minSamples = 40
	stallOver  = 25 // ms above the median that counts as a stall
	stallShare = 8  // percent of stalled samples that people notice
	slowMedian = 40 // ms
)

type Stats struct {
	Median  int  `json:"median"`
	P95     int  `json:"p95"`
	Stalled int  `json:"stalled"` // percent of samples far above the median
	Jittery bool `json:"jittery"` // normally fast, but stalls often
	Slow    bool `json:"slow"`    // slow all the time
}

// Tracker is safe for concurrent use. The zero value is ready.
type Tracker struct {
	mu   sync.Mutex
	ring [window]int
	n    int // total samples added
}

func (t *Tracker) Add(ms int) {
	t.mu.Lock()
	t.ring[t.n%window] = ms
	t.n++
	t.mu.Unlock()
}

func (t *Tracker) Reset() {
	t.mu.Lock()
	t.n = 0
	t.mu.Unlock()
}

// Stats returns ok=false until something has been measured.
func (t *Tracker) Stats() (s Stats, ok bool) {
	t.mu.Lock()
	n := min(t.n, window)
	v := append([]int(nil), t.ring[:n]...)
	t.mu.Unlock()
	if n == 0 {
		return Stats{}, false
	}
	sort.Ints(v)
	s.Median = v[n/2]
	s.P95 = v[min(n-1, n*95/100)]
	stalled := 0
	for _, ms := range v {
		if ms > s.Median+stallOver {
			stalled++
		}
	}
	s.Stalled = stalled * 100 / n
	if n >= minSamples {
		s.Slow = s.Median > slowMedian
		s.Jittery = !s.Slow && s.Stalled >= stallShare
	}
	return s, true
}

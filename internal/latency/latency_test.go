package latency

import "testing"

func fill(fast, slow, every int) *Tracker {
	t := &Tracker{}
	for i := 0; i < window; i++ {
		if every > 0 && i%every == 0 {
			t.Add(slow)
		} else {
			t.Add(fast)
		}
	}
	return t
}

func TestStats(t *testing.T) {
	for _, c := range []struct {
		name          string
		tr            *Tracker
		jittery, slow bool
	}{
		// Measured on a Mac: median 4 ms, about 22% of pings over 30 ms with
		// AirDrop and Wi-Fi scans active, about 11% with AirDrop alone.
		{"airdrop and scans", fill(4, 90, 5), true, false},
		{"airdrop only", fill(4, 60, 9), true, false},
		{"awdl off", fill(4, 25, 20), false, false},
		{"rare hiccup", fill(4, 150, 50), false, false},
		{"slow network", fill(80, 80, 0), false, true},
	} {
		s, ok := c.tr.Stats()
		if !ok || s.Jittery != c.jittery || s.Slow != c.slow {
			t.Errorf("%s: %+v ok=%v", c.name, s, ok)
		}
	}
}

func TestNeedsEnoughSamples(t *testing.T) {
	var tr Tracker
	if _, ok := tr.Stats(); ok {
		t.Fatal("no samples yet")
	}
	for i := 0; i < 10; i++ {
		tr.Add(4 + 100*(i%2))
	}
	if s, ok := tr.Stats(); !ok || s.Jittery {
		t.Fatalf("must not judge from 10 samples: %+v", s)
	}
	tr.Reset()
	if _, ok := tr.Stats(); ok {
		t.Fatal("reset must forget samples")
	}
}

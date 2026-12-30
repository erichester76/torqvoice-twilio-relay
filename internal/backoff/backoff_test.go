package backoff

import (
	"math/rand"
	"testing"
	"time"
)

func TestDelayCapsAndGrows(t *testing.T) {
	base := time.Second
	max := 8 * time.Second
	rng := rand.New(rand.NewSource(1))

	for attempt := 1; attempt <= 3; attempt++ {
		cap := base * time.Duration(1<<uint(attempt-1))
		for i := 0; i < 50; i++ {
			d := Delay(attempt, base, max, rng)
			if d < 0 || d > cap {
				t.Fatalf("attempt %d delay %s outside [0, %s]", attempt, d, cap)
			}
		}
	}
	for i := 0; i < 50; i++ {
		d := Delay(10, base, max, rng)
		if d < 0 || d > max {
			t.Fatalf("capped delay %s outside [0, %s]", d, max)
		}
	}
}

func TestDelayWithoutRNGReturnsCap(t *testing.T) {
	if got := Delay(1, time.Second, time.Minute, nil); got != time.Second {
		t.Fatalf("got %s", got)
	}
	if got := Delay(4, time.Second, 5*time.Second, nil); got != 5*time.Second {
		t.Fatalf("got %s", got)
	}
}

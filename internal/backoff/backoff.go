// Package backoff computes retry delays for undelivered webhooks.
package backoff

import (
	"math"
	"math/rand"
	"time"
)

// Delay returns an exponential backoff with full jitter, capped at max.
// attempt is 1-based (the attempt that just failed).
//
//	cap = min(max, base * 2^(attempt-1))
//	delay = random duration in [0, cap]
//
// Full jitter avoids synchronized retries when TorqVoice comes back.
func Delay(attempt int, base, max time.Duration, rng *rand.Rand) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	shift := attempt - 1
	if shift > 30 {
		shift = 30
	}
	capNs := float64(base) * math.Pow(2, float64(shift))
	if capNs > float64(max) {
		capNs = float64(max)
	}
	if capNs < 1 {
		capNs = 1
	}
	if rng == nil {
		return time.Duration(capNs)
	}
	return time.Duration(rng.Int63n(int64(capNs) + 1))
}

package bench

import (
	"math"
	"slices"
	"time"
)

// MinTailSamples is the smallest sample for which a p95 is reported as such.
const MinTailSamples = 20

type Stats struct {
	N     int      `json:"n"`
	P50MS float64  `json:"p50_ms"`
	P95MS *float64 `json:"p95_ms"` // null when n < MinTailSamples
	MinMS float64  `json:"min_ms"`
	MaxMS float64  `json:"max_ms"`
}

// Summarize uses nearest-rank percentiles and withholds p95 for small samples.
func Summarize(d []time.Duration) Stats {
	if len(d) == 0 {
		return Stats{}
	}
	s := slices.Clone(d)
	slices.Sort(s)
	ms := func(v time.Duration) float64 { return float64(v.Microseconds()) / 1000 }
	rank := func(p float64) time.Duration { return s[int(math.Ceil(p*float64(len(s))))-1] }
	out := Stats{N: len(s), P50MS: ms(rank(.5)), MinMS: ms(s[0]), MaxMS: ms(s[len(s)-1])}
	if len(s) >= MinTailSamples {
		v := ms(rank(.95))
		out.P95MS = &v
	}
	return out
}

package main

import (
	"math"
	"math/bits"
	"time"
)

// The first 32 buckets are exact microseconds; subsequent buckets keep four
// bits of precision. Storage does not depend on duration or event rate.
type soakHistogram struct {
	buckets [1024]int
	count   int
	max     time.Duration
}

func (h *soakHistogram) add(d time.Duration) {
	d = max(d, 0)
	u := uint64(d.Microseconds())
	shift := max(bits.Len64(u)-5, 0)
	index := int(u)
	if shift != 0 {
		index = shift*16 + int(u>>shift)
	}
	h.buckets[index]++
	h.count++
	h.max = max(h.max, d)
}

func (h *soakHistogram) quantile(q float64) float64 {
	if h.count == 0 {
		return 0
	}
	remaining := int(math.Ceil(q * float64(h.count)))
	for i, n := range h.buckets {
		remaining -= n
		if remaining > 0 {
			continue
		}
		upper := int64(i + 1)
		if i >= 32 {
			shift := i/16 - 1
			upper = int64(17+i%16) << shift
		}
		if upper > h.max.Microseconds() {
			return float64(h.max) / float64(time.Millisecond)
		}
		return float64(upper) / 1000
	}
	return 0
}

func (h *soakHistogram) result() distribution {
	return distribution{h.count, h.quantile(.50), h.quantile(.95), h.quantile(.99), float64(h.max) / float64(time.Millisecond)}
}

// expire runs under book.mu. Completing a publication folds its aggregate
// into fixed-size state; callbacks beyond the window count as unobserved.
func (b *book) expire(now time.Time) {
	if b.soak == nil || now.Sub(b.soakSwept) < time.Second {
		return
	}
	b.soakSwept = now
	for id, p := range b.publications {
		if !p.complete || now.Sub(p.start) < 30*time.Second {
			continue
		}
		if p.success && p.measured {
			b.soak.Expected += p.expected
			b.soak.Received += len(p.seen)
			for _, latency := range p.latencies {
				b.soakLatency.add(latency)
			}
		}
		key := mainPublication{p.config, p.version}
		if b.byVersion[key] == id {
			delete(b.byVersion, key)
		}
		delete(b.publications, id)
	}
}

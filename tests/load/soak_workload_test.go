package main

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestSoakConfigSelectionIsReproducibleAndSkewed(t *testing.T) {
	sample := func(seed uint64) []int {
		r := runner{soakSeed: seed}
		rng := r.rng(5)
		results := make([]int, 1000)
		for i := range results {
			results[i] = hotConfig(rng, 10)
		}
		return results
	}
	first := sample(12)
	if !reflect.DeepEqual(first, sample(12)) || reflect.DeepEqual(first, sample(13)) {
		t.Fatal("choices are not controlled by the seed")
	}
	hot := 0
	for _, n := range first {
		if n < 2 {
			hot++
		}
	}
	if hot < 550 || hot > 800 {
		t.Fatalf("unexpected hot traffic share: %d/1000", hot)
	}
}

func TestSoakScheduleStaysInsideMeasurementAndCountsDrops(t *testing.T) {
	r := runner{ctx: context.Background(), soakPath: "enabled", soakSeed: 21}
	var c counters
	var times []time.Time
	r.schedule(40*time.Millisecond, 100, 7, func(i int, at time.Time) bool {
		times = append(times, at)
		return i != 1
	}, &c)
	if c.Scheduled != 4 || c.Dropped != 1 || len(times) != 4 {
		t.Fatalf("scheduled=%d dropped=%d timestamps=%d", c.Scheduled, c.Dropped, len(times))
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < 5*time.Millisecond || gap > 15*time.Millisecond {
			t.Fatalf("out-of-slot jitter: %s", gap)
		}
	}
}

func TestSoakExpiredAttemptPreservesRetryVersionRecording(t *testing.T) {
	r := runner{size: 32, book: book{
		publications: map[int64]*publication{}, soak: &notificationResult{}, byVersion: map[mainPublication]int64{},
	}}
	old, _ := r.book.register(1, false, 1, true, 7, "", r.payload)
	r.book.publications[old].start = time.Now().Add(-31 * time.Second)
	r.book.publications[old].complete = true
	newer, _ := r.book.register(1, false, 1, true, 7, "", r.payload)
	r.book.expire(time.Now().Add(time.Second))
	if _, exists := r.book.publications[old]; exists || r.book.byVersion[mainPublication{1, 7}] != newer {
		t.Fatal("expired failed attempt removed the version mapping for its retry")
	}
}

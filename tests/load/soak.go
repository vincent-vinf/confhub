package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"
)

type soakCounts struct {
	Scheduled int64         `json:"scheduled"`
	Dropped   int64         `json:"dropped"`
	OK        int64         `json:"ok"`
	Errors    int64         `json:"errors"`
	Status    map[int]int64 `json:"status"`
}

func takeSoakCounts(c *counters) soakCounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := soakCounts{c.Scheduled, c.Dropped, c.OK, c.Errors, make(map[int]int64, len(c.Status))}
	for status, n := range c.Status {
		out.Status[status] = n
	}
	return out
}

func (c soakCounts) since(prev soakCounts) soakCounts {
	delta := soakCounts{c.Scheduled - prev.Scheduled, c.Dropped - prev.Dropped, c.OK - prev.OK, c.Errors - prev.Errors, make(map[int]int64)}
	for status, n := range c.Status {
		if diff := n - prev.Status[status]; diff != 0 {
			delta.Status[status] = diff
		}
	}
	return delta
}

type soakOperationSample struct {
	Total soakCounts `json:"total"`
	Delta soakCounts `json:"delta"`
}

type soakResources struct {
	Goroutines    int    `json:"goroutines"`
	HeapObjects   uint64 `json:"heap_objects"`
	HeapBytes     uint64 `json:"heap_bytes"`
	GoMemoryBytes uint64 `json:"go_memory_bytes"`
	ReleasedBytes uint64 `json:"heap_released_bytes"`
	GCCycles      uint64 `json:"gc_cycles"`
}

func readSoakResources() soakResources {
	samples := []metrics.Sample{
		{Name: "/gc/heap/objects:objects"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)
	return soakResources{runtime.NumGoroutine(), samples[0].Value.Uint64(), samples[1].Value.Uint64(), samples[2].Value.Uint64(), samples[3].Value.Uint64(), samples[4].Value.Uint64()}
}

type soakFinalizedNotifications struct {
	Expected   int     `json:"expected"`
	Received   int     `json:"received"`
	Unobserved int     `json:"unobserved"`
	P99MS      float64 `json:"p99_ms"`
}

type soakNotifications struct {
	notificationResult
	Finalized soakFinalizedNotifications `json:"finalized"`
}

func takeSoakNotifications(b *book, dropped int64) soakNotifications {
	// Read finalized counts first: they can only grow, so the immediately
	// following total snapshot always includes at least these observations.
	var finalized soakFinalizedNotifications
	b.mu.Lock()
	if b.soak != nil {
		finalized.Expected, finalized.Received = b.soak.Expected, b.soak.Received
		finalized.Unobserved = finalized.Expected - finalized.Received
		finalized.P99MS = b.soakLatency.quantile(.99)
	}
	b.mu.Unlock()
	total := b.result()
	total.RecorderDropped = dropped
	return soakNotifications{total, finalized}
}

type soakSample struct {
	UTC                  time.Time           `json:"utc"`
	ElapsedSeconds       float64             `json:"elapsed_seconds"`
	WindowSeconds        float64             `json:"window_seconds"`
	WindowStartPhase     string              `json:"window_start_phase"`
	Phase                string              `json:"phase"`
	Final                bool                `json:"final"`
	Planned              int                 `json:"planned_clients"`
	Connected            int64               `json:"connected_clients"`
	Online               *int                `json:"online_clients"`
	OnlineError          string              `json:"online_error,omitempty"`
	Get                  soakOperationSample `json:"get"`
	Publish              soakOperationSample `json:"publish"`
	RecorderDropped      int64               `json:"recorder_dropped"`
	RecorderDroppedDelta int64               `json:"recorder_dropped_delta"`
	Resources            soakResources       `json:"runtime"`
	Notification         soakNotifications   `json:"notification"`
	RollbackSuccess      int64               `json:"rollback_success"`
	RollbackErrors       int64               `json:"rollback_errors"`
	ChurnSuccess         int64               `json:"churn_success"`
	ChurnErrors          int64               `json:"churn_errors"`

	Recovery publicationRecoveryStats `json:"publication_recovery"`
}

// startSoak owns its append file and one sampler goroutine. Stop (even after
// cancellation) and check its error before changing any runner setup state.
// Planned clients, start time, and admin configuration must remain immutable;
// phase and ready subscriptions use the runner's atomic fields. Counters are
// cumulative, including across phase changes. Window boundaries are snapshots,
// not individual event timestamps; requests can finish in a later window.
func startSoak(r *runner, path string, interval time.Duration) (func() error, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("soak sample interval must be positive: %s", interval)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	enc := json.NewEncoder(f)
	phase, _ := r.soakPhase.Load().(string)
	previous := soakSample{Phase: phase}
	last := r.soakStarted
	stop, done := make(chan struct{}), make(chan struct{})
	appendSample := func(final bool) error {
		now := time.Now()
		phase, _ := r.soakPhase.Load().(string)
		get, publish := takeSoakCounts(&r.out.Get), takeSoakCounts(&r.out.Publish)
		dropped := r.recorderDropped.Load()
		sample := soakSample{
			UTC: now.UTC(), ElapsedSeconds: now.Sub(r.soakStarted).Seconds(),
			WindowSeconds: now.Sub(last).Seconds(), WindowStartPhase: previous.Phase, Phase: phase, Final: final,
			Planned: r.out.Clients, Connected: r.soakReady.Load(),
			Get:             soakOperationSample{get, get.since(previous.Get.Total)},
			Publish:         soakOperationSample{publish, publish.since(previous.Publish.Total)},
			Recovery:        r.recovery.snapshot(),
			RecorderDropped: dropped, RecorderDroppedDelta: dropped - previous.RecorderDropped,
			Resources: readSoakResources(), Notification: takeSoakNotifications(&r.book, dropped),
			RollbackSuccess: r.rollbackSuccess.Load(), RollbackErrors: r.rollbackErrors.Load(),
			ChurnSuccess: r.churnSuccess.Load(), ChurnErrors: r.churnErrors.Load(),
		}
		if phase == "measure" && !final {
			count, err := soakOnline(r, stop)
			if err != nil {
				sample.OnlineError = err.Error()
			} else {
				sample.Online = &count
			}
		}
		if err := enc.Encode(sample); err != nil {
			return fmt.Errorf("append soak sample: %w", err)
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("sync soak sample: %w", err)
		}
		last, previous = now, sample
		return nil
	}
	if err := appendSample(false); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	var sampleErr error
	go func() {
		defer close(done)
		defer func() { sampleErr = errors.Join(sampleErr, f.Close()) }()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			// Give stop priority over an already queued tick.
			select {
			case <-stop:
				sampleErr = appendSample(true)
				return
			default:
			}
			select {
			case <-stop:
				sampleErr = appendSample(true)
				return
			case <-ticker.C:
				if sampleErr = appendSample(false); sampleErr != nil {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() error {
		once.Do(func() { close(stop) })
		<-done
		return sampleErr
	}, nil
}

// The census describes the admin's TTL-based presence, not the number of
// successful initial subscriptions. Only retain one page and give the whole
// scan a deadline independent of the per-request timeout in runner.api.
func soakOnline(r *runner, stop <-chan struct{}) (int, error) {
	ctx, cancel := context.WithTimeout(r.ctx, max(r.timeout, 15*time.Second))
	defer cancel()
	// Use only the stable request configuration with the census context.
	api := runner{ctx: ctx, timeout: r.timeout, addresses: r.addresses, admins: r.admins}
	query := url.Values{"tag": {"run"}, "tag_value": {r.namespace}, "limit": {"100"}}
	count, after := 0, ""
	for {
		select {
		case <-stop:
			return 0, errors.New("online census stopped")
		default:
		}
		query.Set("after", after)
		var page struct {
			Clients []struct {
				ID string `json:"id"`
			} `json:"clients"`
			Next string `json:"next_after"`
		}
		status, err := api.api(0, http.MethodGet, "/api/admin/clients?"+query.Encode(), nil, &page)
		if ctx.Err() != nil {
			return 0, fmt.Errorf("online census: %w", ctx.Err())
		}
		if err != nil {
			// Do not persist potentially sensitive request or response detail.
			if status != 0 && status != http.StatusOK {
				return 0, fmt.Errorf("online census: HTTP %d", status)
			}
			return 0, errors.New("online census request or decode failed")
		}
		count += len(page.Clients)
		if page.Next == "" {
			return count, nil
		}
		if page.Next == after {
			return 0, errors.New("online census cursor did not advance")
		}
		after = page.Next
	}
}

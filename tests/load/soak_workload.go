package main

import (
	"context"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	sdk "github.com/vincent-vinf/confhub/sdk/go"
)

func (r *runner) rng(stream uint64) *rand.Rand {
	return rand.New(rand.NewPCG(r.soakSeed, stream))
}

func hotConfig(random *rand.Rand, configs int) int {
	if random.IntN(100) < 60 {
		return random.IntN(min(configs, 2))
	}
	return random.IntN(configs)
}

// Each slot has bounded jitter. Keep a wall-clock-shaped open loop with the
// same offered rate, without a millisecond ticker waking for several days.
func (r *runner) schedule(duration time.Duration, rate int, stream uint64, offer func(int, time.Time) bool, c *counters) {
	if r.soakPath == "" {
		schedule(r.ctx, duration, rate, offer, c)
		return
	}
	if rate == 0 || duration <= 0 {
		return
	}
	start := time.Now()
	random := r.rng(stream)
	for i := 0; i < int(duration.Seconds()*float64(rate)); i++ {
		seconds := (float64(i) + .45 + .5*random.Float64()) / float64(rate)
		planned := start.Add(time.Duration(seconds * float64(time.Second)))
		if !waitSoak(r.ctx, time.Until(planned)) {
			return
		}
		ok := offer(i, planned)
		c.mu.Lock()
		c.Scheduled++
		if !ok {
			c.Dropped++
		}
		c.mu.Unlock()
	}
	waitSoak(r.ctx, time.Until(start.Add(duration)))
}

func waitSoak(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return ctx.Err() == nil
	}
}

func validSoakContent(s string, size int) bool {
	if len(s) != size {
		return false
	}
	prefix, found := strings.CutPrefix(s, "load|")
	if !found {
		return false
	}
	marker, filler, found := strings.Cut(prefix, "|")
	id, err := strconv.ParseInt(marker, 10, 64)
	return found && err == nil && id >= 0 && strings.Trim(filler, "x") == ""
}

// Churn clients exercise lifecycles without disrupting the steady cohort or
// changing its expected delivery counts. Give them a separate presence tag.
func (r *runner) churn(ctx context.Context) {
	var workers sync.WaitGroup
	for worker := 0; worker < r.churnWorkers; worker++ {
		workers.Go(func() {
			random := r.rng(1000 + uint64(worker))
			for waitSoak(ctx, time.Duration(5+random.IntN(40))*time.Second) {
				key := r.fixtures[hotConfig(random, len(r.fixtures))].key
				env := "normal"
				if random.IntN(5) == 0 {
					env = "gray"
				}
				c, err := sdk.New(sdk.Options{Addresses: []string{r.addresses[random.IntN(len(r.addresses))]}, Tags: map[string]string{"run": r.namespace + "-probe", "env": env}, Timeout: r.timeout})
				if err != nil {
					r.churnErrors.Add(1)
					continue
				}
				life, cancel := context.WithCancel(ctx)
				err = c.Subscribe(life, key, func(_ context.Context, value sdk.Snapshot) {
					if value.Deleted || value.Key != key || value.Beta != (env == "gray") || !validSoakContent(value.Content, r.size) {
						r.churnErrors.Add(1)
					}
				})
				if err == nil {
					r.churnSuccess.Add(1)
					waitSoak(life, time.Duration(10+random.IntN(50))*time.Second)
				} else if ctx.Err() == nil {
					r.churnErrors.Add(1)
				}
				cancel()
				closeCtx, finish := context.WithTimeout(context.Background(), r.timeout)
				if err := c.Close(closeCtx); err != nil {
					r.churnErrors.Add(1)
				}
				finish()
			}
		})
	}
	workers.Wait()
}

func soakReadURL(address string, key sdk.Key, gray bool) string {
	params := url.Values{"namespace": {key.Namespace}, "group": {key.Group}, "name": {key.Name}}
	if gray {
		params.Set("tags", `{"env":"gray"}`)
	}
	return address + "/api/client/config?" + params.Encode()
}

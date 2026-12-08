package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readSoakSamples(t *testing.T, path string) []soakSample {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []soakSample
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var sample soakSample
		if err := json.Unmarshal(lines.Bytes(), &sample); err != nil {
			t.Fatal(err)
		}
		out = append(out, sample)
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSoakAppendsFinalWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "soak.jsonl")
	const existing = "{\"phase\":\"previous run\"}\n"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &runner{soakStarted: time.Now().Add(-80 * time.Hour)}
	r.out.Clients = 4
	r.soakReady.Store(1)
	r.soakPhase.Store("setup")
	stop, err := startSoak(r, path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	r.soakPhase.Store("warmup")
	r.soakReady.Store(3)
	r.recorderDropped.Add(2)
	r.rollbackSuccess.Add(3)
	r.rollbackErrors.Add(4)
	r.churnSuccess.Add(5)
	r.churnErrors.Add(6)
	r.book.mu.Lock()
	r.book.soak = &notificationResult{Expected: 3, Received: 1}
	r.book.soakLatency.add(time.Millisecond)
	r.book.publications = map[int64]*publication{
		1: {expected: 2, measured: true, success: true, seen: map[int]bool{0: true}, latencies: []time.Duration{2 * time.Millisecond}},
	}
	r.book.mu.Unlock()
	r.out.Get.mu.Lock()
	r.out.Get.Scheduled, r.out.Get.Dropped, r.out.Get.OK = 3, 1, 2
	r.out.Get.Status = map[int]int64{200: 2}
	r.out.Get.mu.Unlock()
	for range 2 {
		if err := stop(); err != nil {
			t.Fatal(err)
		}
	}
	samples := readSoakSamples(t, path)
	if len(samples) != 3 || samples[0].Phase != "previous run" || samples[1].Final || !samples[2].Final {
		t.Fatalf("unexpected append/final sequence: %+v", samples)
	}
	last := samples[2]
	if last.Phase != "warmup" || last.WindowStartPhase != "setup" || last.UTC.Location() != time.UTC || last.ElapsedSeconds < (80*time.Hour).Seconds() || last.WindowSeconds >= time.Hour.Seconds() {
		t.Fatalf("unexpected timing: %+v", last)
	}
	if last.Planned != 4 || last.Connected != 3 || last.RecorderDroppedDelta != 2 || last.Get.Delta.Scheduled != 3 || last.Get.Delta.Dropped != 1 || last.Get.Delta.Status[200] != 2 || last.Resources.Goroutines == 0 || last.Resources.GoMemoryBytes == 0 {
		t.Fatalf("unexpected counts: %+v", last)
	}
	n := last.Notification
	if n.Expected != 5 || n.Received != 2 || n.Unobserved != 3 || n.Finalized != (soakFinalizedNotifications{Expected: 3, Received: 1, Unobserved: 2, P99MS: 1}) || n.RecorderDropped != 2 || n.Latency.P99 != 2 {
		t.Fatalf("unexpected notification totals: %+v", n)
	}
	if last.RollbackSuccess != 3 || last.RollbackErrors != 4 || last.ChurnSuccess != 5 || last.ChurnErrors != 6 {
		t.Fatalf("unexpected rollback/churn totals: %+v", last)
	}
}

func TestSoakPeriodicCensus(t *testing.T) {
	r := &runner{soakStarted: time.Now(), ctx: context.Background(), timeout: time.Second, namespace: "run & name"}
	var completed = make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if req.URL.Path != "/api/admin/clients" || q.Get("tag") != "run" || q.Get("tag_value") != r.namespace || q.Get("limit") != "100" {
			t.Errorf("bad census request: %s", req.URL)
		}
		switch q.Get("after") {
		case "":
			fmt.Fprint(w, `{"clients":[{"id":"a"},{"id":"b"}],"next_after":"b +"}`)
		case "b +":
			fmt.Fprint(w, `{"clients":[{"id":"c"}]}`)
			select {
			case completed <- struct{}{}:
			default:
			}
		default:
			t.Errorf("unexpected cursor: %s", q.Get("after"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	r.addresses, r.admins = []string{server.URL}, []*http.Client{server.Client()}
	r.soakPhase.Store("setup")
	path := filepath.Join(t.TempDir(), "periodic.jsonl")
	stop, err := startSoak(r, path, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	r.soakPhase.Store("measure")
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("no periodic census")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, sample := range readSoakSamples(t, path) {
		if !sample.Final && sample.Phase == "measure" && sample.Online != nil && *sample.Online == 3 && sample.OnlineError == "" {
			return
		}
	}
	t.Fatal("no successful periodic census sample")
}

func TestSoakCensusFailureIsNotZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	r := &runner{soakStarted: time.Now(), ctx: context.Background(), timeout: time.Second}
	r.addresses, r.admins = []string{server.URL}, []*http.Client{server.Client()}
	r.soakPhase.Store("measure")
	path := filepath.Join(t.TempDir(), "errors.jsonl")
	stop, err := startSoak(r, path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	first := readSoakSamples(t, path)[0]
	if first.Online != nil || first.OnlineError != "online census: HTTP 503" {
		t.Fatalf("unavailable census reported as a count: %+v", first)
	}
}

func TestSoakCountCopiesAndDifferences(t *testing.T) {
	c := &counters{Scheduled: 5, Dropped: 1, OK: 3, Errors: 1, Status: map[int]int64{200: 3, 500: 1}}
	before := takeSoakCounts(c)
	c.Scheduled, c.Dropped, c.OK, c.Errors = 10, 2, 7, 2
	c.Status[200], c.Status[503] = 7, 1
	after := takeSoakCounts(c)
	delta := after.since(before)
	if delta.Scheduled != 5 || delta.Dropped != 1 || delta.OK != 4 || delta.Errors != 1 || len(delta.Status) != 2 || delta.Status[200] != 4 || delta.Status[503] != 1 {
		t.Fatalf("unexpected window: %+v", delta)
	}
}

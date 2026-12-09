package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sdk "github.com/vincent-vinf/confhub/sdk/go"
)

func TestPublicationResumesAfterUncertainWrite(t *testing.T) {
	for _, tc := range []struct {
		name           string
		beta, rollback bool
		firstStatus    int
		commit         bool
		lateCommit     bool
		waitForExpiry  bool
		readFailures   int
	}{
		{name: "main response lost after commit", commit: true},
		{name: "beta response lost after commit", beta: true, commit: true},
		{name: "rollback response lost and read-back unavailable", rollback: true, commit: true, readFailures: 2},
		{name: "first write rejected by revision check", firstStatus: http.StatusConflict},
		{name: "write committed despite server error", firstStatus: http.StatusServiceUnavailable, commit: true},
		{name: "first read-back precedes commit", commit: true, lateCommit: true},
		{name: "write never committed", waitForExpiry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			writes, reads := 0, 0
			server := state{ID: "config-id", Revision: 10, Version: 4}
			main, beta, action := "current main", "current beta", "save"
			var deferredContent string
			var source int64
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if req.Method == http.MethodGet {
					reads++
					if reads <= tc.readFailures {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(object{
						"id": server.ID, "revision": server.Revision, "global_version": server.Version,
						"versions": map[int64]object{server.Version: {"content": main, "action": action, "source_version": source}},
						"beta":     object{"content": beta},
					})
					if tc.lateCommit && reads == 1 {
						server.Revision++
						server.Version++
						main = deferredContent
					}
					return
				}
				var edit struct {
					Revision int64  `json:"expected_revision"`
					Source   int64  `json:"source_version"`
					Target   string `json:"target"`
					Content  string `json:"content"`
				}
				if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writes++
				if writes == 1 && tc.firstStatus == http.StatusConflict {
					server.Revision += 2
					server.Version += 2
					main = "externally updated main"
					w.WriteHeader(tc.firstStatus)
					return
				}
				if edit.Revision != server.Revision {
					w.WriteHeader(http.StatusConflict)
					return
				}
				if writes == 1 && tc.lateCommit {
					deferredContent = edit.Content
				} else if writes > 1 || tc.commit {
					server.Revision++
					if edit.Target == "beta" {
						beta = edit.Content
					} else {
						server.Version++
						main, action, source = edit.Content, "save", 0
						if req.Method == http.MethodPost {
							if edit.Source != 3 {
								t.Errorf("rollback source = %d, want 3", edit.Source)
							}
							main, action, source = "previous main", "rollback", edit.Source
						}
					}
				}
				if writes == 1 {
					if tc.firstStatus != 0 {
						w.WriteHeader(tc.firstStatus)
						return
					}
					panic(http.ErrAbortHandler) // Drop the response without a second write.
				}
				_ = json.NewEncoder(w).Encode(object{"state": server, "changed": true})
			}))
			defer backend.Close()
			key := sdk.Key{Namespace: "load", Group: "load", Name: "config-0"}
			r := runner{
				ctx: context.Background(), timeout: time.Second, size: 32,
				addresses: []string{backend.URL}, admins: []*http.Client{backend.Client()},
				fixtures:    []fixture{{key: key, state: server, main: main, beta: beta, previousVersion: 3, previousMain: "previous main"}},
				book:        book{publications: map[int64]*publication{}, soak: &notificationResult{}, byVersion: map[mainPublication]int64{}},
				subscribers: []subscriber{{gray: tc.beta}},
			}
			if status, err, _ := r.deliver(0, tc.beta, true, tc.rollback); status != tc.firstStatus || err == nil {
				t.Fatalf("first attempt = %d, %v; want original error with status %d", status, err, tc.firstStatus)
			}
			if tc.lateCommit || tc.waitForExpiry {
				if r.fixtures[0].readback == nil || r.book.publications[1].complete {
					t.Fatal("unchanged read-back finished an uncertain publication before the grace period")
				}
			}
			if tc.waitForExpiry {
				time.Sleep(r.timeout)
			}
			for i := 1; i < tc.readFailures; i++ {
				if status, err, _ := r.deliver(0, false, true, false); status != 0 || err == nil {
					t.Fatalf("slot during failed read-back = %d, %v; must not write", status, err)
				}
			}
			if status, err, _ := r.deliver(0, false, true, false); status != http.StatusOK || err != nil {
				t.Fatalf("next scheduled write = %d, %v; want 200 without replaying the original write", status, err)
			}
			mu.Lock()
			defer mu.Unlock()
			wantReads := tc.readFailures + 1
			if tc.lateCommit || tc.waitForExpiry {
				wantReads++
			}
			if writes != 2 || reads != wantReads || r.fixtures[0].state != server || r.fixtures[0].main != main || r.fixtures[0].beta != beta {
				t.Fatalf("writes=%d reads=%d fixture=%+v server=%+v", writes, reads, r.fixtures[0], server)
			}
			confirmed := tc.commit && !tc.rollback
			if p := r.book.publications[1]; !p.complete || p.success != confirmed {
				t.Fatalf("first attempt: complete=%t confirmed=%t, want complete and confirmed=%t", p.complete, p.success, confirmed)
			}
			stats := r.recovery.snapshot()
			if stats.Refreshed != 1 || stats.ReadErrors != int64(tc.readFailures) || stats.SkippedWrites != int64(max(0, tc.readFailures-1)) ||
				(stats.ConfirmedCommitted == 1) != confirmed || (stats.MatchedRollbacks == 1) != tc.rollback {
				t.Fatalf("read-back metrics = %+v", stats)
			}
		})
	}
}

func TestPendingPublicationPreventsConvergence(t *testing.T) {
	r := runner{
		ctx:         context.Background(),
		fixtures:    []fixture{{state: state{Version: 3}, main: "before", readback: &publicationReadback{}}},
		subscribers: []subscriber{{config: 0}},
		book:        book{latest: map[int]sdk.Snapshot{0: {Version: 3, Content: "before"}}},
	}
	if r.converge(0) {
		t.Fatal("old SDK value cannot prove convergence while the write result is pending")
	}
	r.fixtures[0].readback = nil
	if !r.converge(0) {
		t.Fatal("matching SDK value should prove convergence once the fixture is resolved")
	}
}

func TestOnlyCommittedPublicationValidatesPredictedContent(t *testing.T) {
	for _, committed := range []bool{false, true} {
		r := runner{size: 32, book: book{
			latest: map[int]sdk.Snapshot{}, publications: map[int64]*publication{},
			soak: &notificationResult{}, byVersion: map[mainPublication]int64{},
		}}
		id, _ := r.book.register(0, false, 1, true, 5, "", r.payload)
		key := sdk.Key{Namespace: "load", Group: "load", Name: "config-0"}
		event := observation{key: key, id: "config-id", value: sdk.Snapshot{
			Key: key, ID: "config-id", Version: 5, Content: r.payload(99),
		}}
		r.observe(event) // It can arrive during the write or its read-back.
		r.book.completePublication(id, committed)
		want := 0
		if committed {
			want = 1
		}
		if got := r.book.result().Invalid; got != want {
			t.Errorf("committed=%t: Invalid=%d, want %d", committed, got, want)
		}
	}
}

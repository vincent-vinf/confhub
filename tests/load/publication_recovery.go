package main

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

var errPublicationSettling = errors.New("previous write may still be committing")

// The worker owns one fixture. While a read-back is pending, the fixture still
// holds the base revision of the failed mutation, and no new write may use it.
type publicationReadback struct {
	id          int64
	beta        bool
	source      int64 // positive for rollback
	content     string
	uncertain   bool // a definitive 409 cannot confirm our write
	measured    bool
	settleUntil time.Time
}

type publicationRecoveryStats struct {
	Refreshed          int64 `json:"refreshed"`
	ConfirmedCommitted int64 `json:"confirmed_committed"`
	MatchedRollbacks   int64 `json:"matched_rollbacks"`
	ReadErrors         int64 `json:"read_errors"`
	SkippedWrites      int64 `json:"skipped_writes"`
}

type publicationRecoveryCounters struct {
	refreshed, confirmed, matchedRollbacks, readErrors, skippedWrites atomic.Int64
}

func (c *publicationRecoveryCounters) snapshot() publicationRecoveryStats {
	return publicationRecoveryStats{
		Refreshed: c.refreshed.Load(), ConfirmedCommitted: c.confirmed.Load(), MatchedRollbacks: c.matchedRollbacks.Load(),
		ReadErrors: c.readErrors.Load(), SkippedWrites: c.skippedWrites.Load(),
	}
}

type readbackVersion struct {
	Content string `json:"content"`
	Action  string `json:"action"`
	Source  int64  `json:"source_version"`
}

type configReadback struct {
	state
	Versions map[int64]readbackVersion `json:"versions"`
	Beta     *struct {
		Content string `json:"content"`
	} `json:"beta"`
}

func (p *publicationReadback) matches(base state, latest configReadback, main readbackVersion) bool {
	if !p.uncertain || latest.Revision != base.Revision+1 {
		return false
	}
	if p.beta {
		return latest.Version == base.Version && latest.Beta != nil && latest.Beta.Content == p.content
	}
	if latest.Version != base.Version+1 || main.Content != p.content {
		return false
	}
	if p.source > 0 {
		return main.Action == "rollback" && main.Source == p.source
	}
	return main.Action == "save"
}

// Resolve the previous mutation without replaying it, even if the initial
// response was lost. The original HTTP failure remains in the request metrics.
func (r *runner) resolvePublication(fi int) error {
	f := &r.fixtures[fi]
	p := f.readback
	if p == nil {
		return nil
	}
	started := time.Now()
	var latest configReadback
	_, err := r.api(fi, http.MethodGet, path(f.key), nil, &latest)
	main, hasMain := latest.Versions[latest.Version]
	if err == nil && (latest.ID != f.state.ID || latest.Revision < f.state.Revision || latest.Version < f.state.Version || !hasMain || (f.beta != "" && latest.Beta == nil)) {
		err = fmt.Errorf("cannot reconcile %s with missing, replaced or older config state", f.key.Name)
	}
	if err != nil {
		if p.measured {
			r.recovery.readErrors.Add(1)
		}
		return err
	}
	if p.uncertain && latest.Revision == f.state.Revision && started.Before(p.settleUntil) {
		// A read-only snapshot can precede a commit even after the HTTP call
		// has failed. Leave the original notification mapping in place.
		return errPublicationSettling
	}
	matched := p.matches(f.state, latest, main)
	// Main/beta saves carry a unique workload payload. Rollback reuses an old
	// payload and source version, so the same result could be another writer's.
	confirmed := matched && p.source == 0
	if latest.Version != f.state.Version {
		if latest.Version == f.state.Version+1 {
			f.previousMain, f.previousVersion = f.main, f.state.Version
		} else {
			// The detail API contains only the current main version. Don't pick
			// a rollback source from before an unexplained version gap.
			f.previousMain, f.previousVersion = "", 0
		}
	}
	f.main, f.state = main.Content, latest.state
	if latest.Beta != nil {
		f.beta = latest.Beta.Content
	}
	f.readback = nil
	r.book.completePublication(p.id, confirmed)
	if p.measured {
		r.recovery.refreshed.Add(1)
		if confirmed {
			r.recovery.confirmed.Add(1)
		} else if matched {
			r.recovery.matchedRollbacks.Add(1)
		}
	}
	return nil
}

func (b *book) completePublication(id int64, success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.publications[id]
	p.complete, p.success = true, success
	if success {
		b.invalid += p.mismatches
	}
}

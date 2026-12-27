package backend

import (
	"context"
	"slices"
	"strings"

	"github.com/dantech2000/refresh/internal/health"
	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// Readiness starts the readiness checks of a cluster on a goroutine of
// the backend and returns at once. The result lands in a later state. One
// run per cluster at a time.
func (b *Live) Readiness(ctx context.Context, key state.Key) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed || b.ctx.Err() != nil:
		return ErrClosing
	case ctx.Err() != nil:
		return ctx.Err()
	case !slices.ContainsFunc(b.clusters, func(c state.Cluster) bool { return c.Key == key }):
		return &ClusterError{key, ErrUnknownCluster}
	}
	if r := b.readiness[key]; r != nil && r.Running() {
		return ErrReadinessRunning
	}
	b.publishedRows = nil
	job := &state.Readiness{StartedAt: b.opts.Now()}
	b.readiness[key] = job
	b.bumpLocked()
	// Under the lock that Run takes to close: the goroutine is one that
	// Run waits for.
	b.wg.Go(func() { b.runReadiness(key, job) })
	return nil
}

// runReadiness runs the checks under the read budget and publishes the
// report.
func (b *Live) runReadiness(key state.Key, job *state.Readiness) {
	ctx, cancel := b.withTimeout()
	defer cancel()
	report, err := health.CheckReadiness(ctx, b.provider.Clients(string(key.Region)), b.deps.Fetch.Fresh(), string(key.Name), "")

	b.mu.Lock()
	// The entry is replaced, never written: a published state holds the
	// pointer of the run in progress.
	if b.readiness[key] != job {
		b.mu.Unlock()
		return
	}
	done := *job
	done.EndedAt = b.opts.Now()
	if err != nil {
		done.Err = err.Error()
		b.say(key, view.Fail, "readiness: "+err.Error())
	} else {
		done.Report = &report
		b.say(key, view.ReadinessStatus(report.Readiness), "readiness: "+strings.ToLower(string(report.Readiness)))
	}
	b.publishedRows = nil
	b.readiness[key] = &done
	b.bumpLocked()
	b.mu.Unlock()
}

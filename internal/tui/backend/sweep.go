package backend

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// summary is what the feed compares between two sweeps of one cluster.
type summary struct {
	version fleet.Version
	// statuses are the EKS statuses of the control plane and of every
	// nodegroup and add-on, by "nodegroup ng-a" and the like.
	statuses map[string]string
}

// doSweep sweeps the fleet once and publishes it: each region as it
// answers, then the summary, the feed lines, and the readiness windows.
func (b *Live) doSweep(fetcher *fleet.Fetcher) {
	started := b.opts.Now()
	b.mu.Lock()
	b.sweep = state.Sweep{Regions: len(b.opts.Regions.Names), StartedAt: started, Count: b.sweep.Count}
	b.bumpLocked()
	b.mu.Unlock()

	ctx, cancel := b.withTimeout()
	defer cancel()
	res := fetcher.Sweep(ctx, b.provider, b.opts.Regions, fleet.SweepOptions{Need: fleet.BackgroundRead(), OnRegion: b.regionDone})

	var sweepErr error
	if len(res.Answered) == 0 && b.ctx.Err() == nil {
		sweepErr = b.explain(ctx, res)
	}
	b.mu.Lock()
	b.finish(res, sweepErr)
	b.bumpLocked()
	b.mu.Unlock()
}

// regionDone takes the snapshots of one region of the sweep in progress
// and publishes the fleet with that region replaced. It is the OnRegion
// function of the sweep, so it must not block.
func (b *Live) regionDone(region string, snaps []*fleet.Snapshot) {
	rows := make([]state.Cluster, 0, len(snaps))
	for _, snap := range snaps {
		rows = append(rows, row(snap))
	}
	b.mu.Lock()
	// A report belongs to one incarnation and version of a cluster.
	current := make(map[state.Key]state.Cluster, len(rows))
	for _, c := range rows {
		current[c.Key] = c
	}
	for _, old := range b.rowsByRegion[region] {
		if next, ok := current[old.Key]; !ok || changedCluster(old, next) {
			b.invalidateLocked(old.Key)
		}
	}
	b.rowsByRegion[region] = rows
	b.sweep.Answered = append(slices.Clone(b.sweep.Answered), region)
	b.rebuildRows()
	b.bumpLocked()
	b.mu.Unlock()
}

// A replacement with the same name must not inherit consent or readiness.
func (b *Live) invalidateLocked(key state.Key) {
	delete(b.readiness, key)
	if key == b.reviewTarget {
		b.nextProposal++
		b.proposal = nil
		b.reviewTarget = state.Key{}
	}
}

func changedCluster(old, next state.Cluster) bool {
	if old.Version != next.Version {
		return true
	}
	return old.Snapshot != nil && next.Snapshot != nil && !old.Snapshot.Cluster.CreatedAt.Equal(next.Snapshot.Cluster.CreatedAt)
}

// rebuildRows replaces the fleet in region and cluster name order.
// The caller holds b.mu.
func (b *Live) rebuildRows() {
	b.publishedRows = nil
	// sweepRegion returns rows in name order. Only the region keys need sorting.
	n := 0
	for _, rows := range b.rowsByRegion {
		n += len(rows)
	}
	out := make([]state.Cluster, 0, n)
	for _, region := range slices.Sorted(maps.Keys(b.rowsByRegion)) {
		out = append(out, b.rowsByRegion[region]...)
	}
	b.clusters = out
}

// compareKeys orders two clusters by region, then by name.
func compareKeys(a, c state.Key) int {
	return cmp.Or(cmp.Compare(a.Region, c.Region), cmp.Compare(a.Name, c.Name))
}

// explain returns why no region answered.
func (b *Live) explain(ctx context.Context, res *fleet.SweepResult) error {
	if b.opts.SweepError != nil {
		return b.opts.SweepError(ctx, res)
	}
	if len(res.Failures) > 0 {
		return errors.New(res.Failures[0].Error)
	}
	return errors.New("every region was skipped: the credentials cannot reach them")
}

// finish records the end of a sweep: the regions that did not answer lose
// their rows, and the feed gets the lines of what changed. The caller
// holds b.mu.
func (b *Live) finish(res *fleet.SweepResult, sweepErr error) {
	if b.reviewTarget != (state.Key{}) && !slices.Contains(res.Answered, string(b.reviewTarget.Region)) {
		b.invalidateLocked(b.reviewTarget)
	}
	for key := range b.readiness {
		if !slices.Contains(res.Answered, string(key.Region)) {
			b.invalidateLocked(key)
			b.publishedRows = nil
		}
	}
	for _, f := range res.Failures {
		delete(b.rowsByRegion, f.Name)
	}
	for _, region := range res.Skipped {
		delete(b.rowsByRegion, region)
	}
	if len(res.Failures)+len(res.Skipped) > 0 {
		b.rebuildRows()
	}
	b.sweep.Answered = res.Answered
	b.sweep.Skipped = res.Skipped
	b.sweep.Failed = res.Failures
	b.sweep.EndedAt = b.opts.Now()
	b.sweep.Count++
	if sweepErr != nil {
		b.sweep.Error = sweepErr.Error()
	}
	for _, f := range res.Failures {
		b.say(state.Key{}, view.Fail, "region "+f.Name+": "+f.Error)
	}
	if len(res.Skipped) > 0 && !slices.Equal(res.Skipped, b.skippedBefore) {
		b.say(state.Key{}, view.Unknown, "skipped "+strconv.Itoa(len(res.Skipped))+" regions closed to the credentials: "+strings.Join(res.Skipped, ", "))
	}
	b.skippedBefore = res.Skipped
	if b.sweep.Count == 1 {
		b.sayFirstSweep()
	} else {
		b.sayChanges()
	}
	// An unavailable region says nothing about deletions. Retain its
	// comparison baseline until a successful list supplies new evidence.
	next := make(map[state.Key]summary, len(b.clusters))
	for key, old := range b.previous {
		if !slices.Contains(res.Answered, string(key.Region)) {
			next[key] = old
		}
	}
	b.previous = next
	for _, c := range b.clusters {
		b.previous[c.Key] = summarize(c)
	}
	b.adopt()
}

// refetchCluster reads one cluster again, after a change on it ended, and
// replaces its row. The whole fleet is not swept for one cluster. A read
// that fails keeps the row of the sweep, which the next sweep replaces:
// a row with nothing read would show a cluster that was read as unknown.
func (b *Live) refetchCluster(key state.Key) {
	ctx, cancel := b.withTimeout()
	defer cancel()
	fetcher := b.deps.Fetch.Fresh()
	snap, err := fetcher.Fetch(ctx, b.provider.Clients(string(key.Region)), string(key.Name), fleet.BackgroundRead())
	if err != nil {
		if b.ctx.Err() == nil {
			b.mu.Lock()
			b.say(key, view.Unknown, "read after the change failed; the next sweep reads it: "+err.Error())
			b.bumpLocked()
			b.mu.Unlock()
		}
		return
	}
	fresh := row(snap)
	b.mu.Lock()
	rows := b.rowsByRegion[string(key.Region)]
	if i := slices.IndexFunc(rows, func(c state.Cluster) bool { return c.Key == key }); i >= 0 {
		rows = slices.Clone(rows)
		if changedCluster(rows[i], fresh) {
			b.invalidateLocked(key)
		}
		rows[i] = fresh
		b.rowsByRegion[string(key.Region)] = rows
		b.rebuildRows()
		b.previous[key] = summarize(fresh)
	}
	b.bumpLocked()
	b.mu.Unlock()
}

// sayFirstSweep writes one summary of the fleet, then one line per
// cluster with an alarm: out of standard support, or a health issue,
// which a resource in a failed status is. A line for each cluster that
// is only stale would flood the feed of a large fleet.
func (b *Live) sayFirstSweep() {
	attention, changing, incomplete := 0, 0, 0
	for _, c := range b.clusters {
		switch c.Status {
		case view.Warn, view.Fail:
			attention++
		case view.Progress:
			changing++
		case view.Unknown:
			incomplete++
		}
	}
	if len(b.clusters) == 0 {
		return
	}
	text := strconv.Itoa(len(b.clusters)) + " clusters: " + strconv.Itoa(attention) + " need attention, " + strconv.Itoa(changing) + " changing"
	if incomplete > 0 {
		text += ", " + strconv.Itoa(incomplete) + " incomplete"
	}
	b.say(state.Key{}, view.Neutral, text)
	for _, c := range b.clusters {
		if text := alarmText(c); text != "" {
			status := view.Warn
			if c.Status == view.Fail {
				status = view.Fail
			}
			b.say(c.Key, status, text)
		}
	}
}

// alarmText says what alarms in a row, from its findings, or "" when
// nothing does.
func alarmText(c state.Cluster) string {
	var parts []string
	if c.Findings.OutOfStandardSupport() {
		parts = append(parts, strings.ToLower(string(c.Findings.Support))+" support")
	}
	switch n := c.Findings.HealthIssues; {
	case n == 1:
		parts = append(parts, "1 health issue")
	case n > 1:
		parts = append(parts, strconv.Itoa(n)+" health issues")
	}
	return strings.Join(parts, ", ")
}

// sayChanges writes one line per cluster whose version, statuses, or
// listing changed since the sweep before.
func (b *Live) sayChanges() {
	seen := map[state.Key]bool{}
	for _, c := range b.clusters {
		seen[c.Key] = true
		now := summarize(c)
		before, ok := b.previous[c.Key]
		if !ok {
			b.say(c.Key, view.Neutral, "new cluster, "+c.Version.String())
			continue
		}
		if before.version != now.version && !now.version.IsZero() && !before.version.IsZero() {
			b.say(c.Key, view.Neutral, "control plane "+before.version.String()+" -> "+now.version.String())
		}
		for _, name := range slices.Sorted(maps.Keys(now.statuses)) {
			if old, had := before.statuses[name]; had && old != now.statuses[name] {
				status := view.StatusOf(now.statuses[name])
				if status == view.Neutral {
					status = view.Healthy
				}
				b.say(c.Key, status, name+" "+old+" -> "+now.statuses[name])
			}
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(b.previous), compareKeys) {
		if !seen[key] && slices.Contains(b.sweep.Answered, string(key.Region)) {
			b.say(key, view.Unknown, "no longer listed")
		}
	}
}

// summarize returns what the feed compares of a row.
func summarize(c state.Cluster) summary {
	s := summary{version: c.Version, statuses: map[string]string{}}
	if c.Snapshot == nil || c.Snapshot.Have.Cluster != fleet.Collected {
		return s
	}
	s.statuses["control plane"] = string(c.Snapshot.Cluster.Status)
	for _, n := range c.Snapshot.Nodegroups {
		if n.State == fleet.Collected {
			s.statuses["nodegroup "+n.Name] = string(n.Status)
		}
	}
	for _, a := range c.Snapshot.Addons {
		if a.State == fleet.Collected {
			s.statuses["add-on "+a.Name] = string(a.Status)
		}
	}
	return s
}

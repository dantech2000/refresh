package fleet

import (
	"time"

	"github.com/dantech2000/refresh/internal/fanout"
)

// Discovery belongs to one provider's sequential background sweeps. Rotate
// whole generations between sweeps so a sweep sees one answer per key,
// expired keys disappear, and no timer or cleanup goroutine is needed.
// Fresh deliberately inherits neither cache.
type Discovery struct {
	lastSweep      time.Time
	releases       *recommendations
	releasesUntil  time.Time
	calendars      *calendarCache
	calendarsUntil time.Time
}

type recommendations struct {
	amis   fanout.Memo[amiKey, string]
	addons fanout.Memo[addonKey, string]
}

type calendarCache = fanout.Memo[string, map[Version]window]

// Next shares only successful catalogue reads. Everything about the live
// cluster, including current AMIs and installed versions, is read again.
func (d *Discovery) Next(base *Fetcher) *Fetcher {
	now := base.Time()
	// A clock correction must not extend either catalogue lifetime.
	if now.Before(d.lastSweep) {
		*d = Discovery{}
	}
	d.lastSweep = now
	if d.releases == nil || !now.Before(d.releasesUntil) {
		d.releases = &recommendations{}
		d.releasesUntil = now.Add(5 * time.Minute)
	}
	if d.calendars == nil || !now.Before(d.calendarsUntil) {
		d.calendars = &calendarCache{}
		d.calendarsUntil = now.Add(6 * time.Hour)
	}
	f := base.Fresh()
	f.shared = d.releases
	f.calendarCache = d.calendars
	return f
}

func (f *Fetcher) releases() *recommendations {
	if f.shared != nil {
		return f.shared
	}
	return &f.local
}
